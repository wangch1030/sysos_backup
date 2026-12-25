// Package agentd 实现常驻 agent 守护进程：与服务端保持一条 mTLS 连接，
// 接收服务端派发的任务（文件备份/恢复、镜像备份/恢复）并执行，回传进度与结果。
//
// 与"客户端 cron 自己跑 remote-backup"不同：任务由服务端编排与派发，
// 服务端因此能集中管理任意主机的备份与**异机恢复**（目标主机 ≠ 源主机）。
package agentd

import (
	"encoding/json"
	"fmt"
	"time"

	"sysos_backup/backup"
	"sysos_backup/image"
	"sysos_backup/internal/agentclient"
	"sysos_backup/internal/wire"
)

// PingInterval 心跳间隔（服务端 90 秒无帧即判掉线）。
const PingInterval = 30 * time.Second

// Run 在已拨号并完成 agent hello 的连接上运行主循环（阻塞）。
// hostID 须与客户端证书 CN 一致；key 为团队仓库密钥（32 字节）；
// defaultRate 是传输限速默认值（字节/秒，0 = 不限速）；
// 任务级 RateLimitKB 非零时覆盖默认值。
// 返回即连接结束（断线/服务端关闭），由调用方决定是否重连。
func Run(c *agentclient.Client, hostID string, key []byte, defaultRate int64) error {
	stop := make(chan struct{})
	defer close(stop)
	go pingLoop(c, stop)

	for {
		ctrl, err := c.Recv()
		if err != nil {
			return err // 连接断开：交由上层重连
		}
		if ctrl.Op != "task" || ctrl.Task == nil {
			continue
		}
		if err := execute(c, hostID, key, defaultRate, ctrl.Task); err != nil {
			_ = c.Send(&wire.Control{Op: "task-result", Task: &wire.TaskMsg{ID: ctrl.Task.ID, Error: err.Error()}})
		}
	}
}

func pingLoop(c *agentclient.Client, stop chan struct{}) {
	t := time.NewTicker(PingInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if err := c.Send(&wire.Control{Op: "ping"}); err != nil {
				return
			}
		}
	}
}

// execute 执行一条任务并回传结果。
func execute(c *agentclient.Client, hostID string, key []byte, defaultRate int64, task *wire.TaskMsg) error {
	progress := func(frac float64, detail string) {
		_ = c.Send(&wire.Control{Op: "task-progress", Task: &wire.TaskMsg{ID: task.ID, Frac: frac, Detail: detail}})
	}
	result := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return c.Send(&wire.Control{Op: "task-result", Task: &wire.TaskMsg{ID: task.ID, Result: b}})
	}
	// 限速：任务级 RateLimitKB 优先，否则用 agent 默认值。
	rate := defaultRate
	if task.RateLimitKB > 0 {
		rate = int64(task.RateLimitKB) * 1024
	}
	newRepo := func(source string) (*agentclient.RemoteRepository, error) {
		repo, err := agentclient.NewRemoteRepository(c, key, hostID, source)
		if err != nil {
			return nil, err
		}
		repo.SetRateLimit(rate)
		return repo, nil
	}

	switch task.Kind {
	case "backup":
		repo, err := newRepo(task.Source)
		if err != nil {
			return err
		}
		opts := backup.Options{Host: hostID, Mode: task.Mode, Progress: func(p backup.Progress) {
			progress(-1, fmt.Sprintf("已扫描 %d 个文件，读取 %d 字节", p.FilesScanned, p.BytesScanned))
		}}
		snap, err := backup.BackupWith(repo, task.Source, task.Tag, opts)
		if err != nil {
			return err
		}
		// stats 回传给控制台做异常检测（变化率/体量突增 = 勒索特征告警）。
		return result(map[string]any{
			"snapshot_id": snap.ID, "files": len(snap.Files),
			"stats": map[string]any{
				"files_scanned":  snap.Stats.FilesScanned,
				"files_changed":  snap.Stats.FilesChanged,
				"bytes_scanned":  snap.Stats.BytesScanned,
				"bytes_uploaded": snap.Stats.BytesUploaded,
			},
		})

	case "restore":
		repo, err := newRepo("")
		if err != nil {
			return err
		}
		files, bytes, err := backup.RestoreWith(repo, task.SnapshotID, task.Dest, func(done, total int64) {
			frac := float64(done) / float64(total)
			if total == 0 {
				frac = 1
			}
			progress(frac, fmt.Sprintf("已恢复 %d/%d 个文件", done, total))
		})
		if err != nil {
			return err
		}
		return result(map[string]any{"files": files, "bytes": bytes})

	case "image-backup":
		repo, err := newRepo(task.Device)
		if err != nil {
			return err
		}
		opts := image.Options{Progress: func(p image.Progress) {
			progress(-1, fmt.Sprintf("已读取 %d 字节，新写入 %d 字节", p.BytesRead, p.BytesUploaded))
		}}
		meta, err := image.Backup(repo, task.Device, task.Tag, opts)
		if err != nil {
			return err
		}
		return result(map[string]any{"image_id": meta.ID})

	case "image-restore":
		repo, err := newRepo("")
		if err != nil {
			return err
		}
		written, err := image.Restore(repo, task.ImageID, task.Dest, image.RestoreOptions{ZeroFill: task.ZeroFill})
		if err != nil {
			return err
		}
		return result(map[string]any{"written": written})

	default:
		return fmt.Errorf("未知任务类型 %q", task.Kind)
	}
}
