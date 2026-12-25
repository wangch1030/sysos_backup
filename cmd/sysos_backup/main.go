// bakup 是文件备份的命令行工具：把目录备份到内容寻址仓库，并从中恢复。
//
// 用法：
//
//	sysos_backup init <仓库目录> [-crypto -pass-file 口令文件]        初始化仓库（可选静态加密）
//	sysos_backup backup <仓库目录> <备份源目录> [-tag 标签] [-mode 模式]  执行备份（只写差异块）
//	sysos_backup snapshots <仓库目录>                                 列出全部恢复点
//	sysos_backup restore <仓库目录> <快照ID> [目标目录]                恢复快照（默认 ./restore-<快照ID>）
//	sysos_backup verify <仓库目录> [快照ID]                           校验完整性（缺省校验全部块）
//	sysos_backup stats <仓库目录>                                     仓库统计（块数/落盘占用）
//	sysos_backup key-export <仓库目录> [-out 文件]                    导出仓库密钥（离线保管）
//
// 加密仓库的所有命令都可用 -pass-file <口令文件> 或 -key-file <密钥文件> 提供凭据。
package main

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/crypto/scrypt"

	"sysos_backup/backup"
	"sysos_backup/image"
	"sysos_backup/internal/agentclient"
	"sysos_backup/internal/agentd"
	"sysos_backup/internal/server"
	"sysos_backup/internal/version"
	"sysos_backup/internal/webserver"
	"sysos_backup/storage"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "init":
		err = cmdInit(os.Args[2:])
	case "passwd":
		err = cmdPasswd(os.Args[2:])
	case "backup":
		err = cmdBackup(os.Args[2:])
	case "snapshots":
		err = cmdSnapshots(os.Args[2:])
	case "restore":
		err = cmdRestore(os.Args[2:])
	case "image-backup":
		err = cmdImageBackup(os.Args[2:])
	case "images":
		err = cmdImages(os.Args[2:])
	case "image-restore":
		err = cmdImageRestore(os.Args[2:])
	case "image-verify":
		err = cmdImageVerify(os.Args[2:])
	case "delete":
		err = cmdDelete(os.Args[2:])
	case "lock":
		err = cmdLock(os.Args[2:])
	case "image-delete":
		err = cmdImageDelete(os.Args[2:])
	case "gc":
		err = cmdGC(os.Args[2:])
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "stats":
		err = cmdStats(os.Args[2:])
	case "key-export":
		err = cmdKeyExport(os.Args[2:])
	case "server":
		err = cmdServer(os.Args[2:])
	case "agent":
		err = cmdAgent(os.Args[2:])
	case "remote-backup":
		err = cmdRemoteBackup(os.Args[2:])
	case "remote-restore":
		err = cmdRemoteRestore(os.Args[2:])
	case "remote-image-restore":
		err = cmdRemoteImageRestore(os.Args[2:])
	case "remote-images":
		err = cmdRemoteImages(os.Args[2:])
	case "web":
		err = cmdWeb(os.Args[2:])
	case "version":
		fmt.Println("sysos_backup", version.Version, version.Commit)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`sysos_backup —— 文件与整机（块级镜像）备份命令行工具

文件备份:
  sysos_backup init <仓库目录> [-crypto -pass-file 口令文件]         初始化仓库（-crypto 启用静态加密）
                          [-cipher aes-256-gcm|chacha20-poly1305]   加密算法（默认 aes-256-gcm）
  sysos_backup passwd <仓库目录> -new-pass-file 文件 [-pass-file 旧]  修改仓库口令（只换锁不动数据）
  sysos_backup backup <仓库目录> <备份源目录> [-tag 标签]            执行备份（只写差异块）
                          [-mode full|incremental|differential]      完全 / 增量（缺省）/ 累计增量
  sysos_backup snapshots <仓库目录>                                 列出全部恢复点
  sysos_backup restore <仓库目录> <快照ID> [目标目录]                恢复快照（默认 ./restore-<快照ID>）

整机镜像备份（块级，跳过未分区空隙与零块）:
  sysos_backup image-backup <仓库目录> <磁盘|镜像文件> [-tag 标签]    镜像备份整块磁盘
  sysos_backup images <仓库目录>                                    列出全部镜像恢复点
  sysos_backup image-restore <仓库目录> <镜像ID> <磁盘|文件> [-zero-fill]  恢复镜像（默认 thin 写入）
  sysos_backup image-verify <仓库目录> [镜像ID]                        校验镜像完整性（逐块重算 SHA-256）

server/agent（多机集中备份）:
  sysos_backup server run <服务目录> [--addr :8443] [--allow h1,h2]  启动备份服务端（首启自动生成 CA/证书）
                        [--admin-addr 127.0.0.1:8081]                启用管理 API（agent 列表/任务派发）
  sysos_backup server add-host <服务目录> <主机ID> [--out 目录]      为主机签发 agent 证书（在服务端机器上执行）
  sysos_backup agent run <地址> [凭据参数] [--retry 5s] [--rate-limit 512KB]  常驻 agent：接收派发任务（断线自动重连，可限速）
  sysos_backup remote-backup <地址> <备份源> [凭据参数]              远程备份（块在本地压缩加密后上传）
                          [-mode full|incremental|differential]      备份模式（缺省增量）
  sysos_backup remote-restore <地址> <快照ID> <目标目录> [凭据参数]  远程恢复
  sysos_backup remote-image-restore <地址> <镜像ID> <磁盘|文件>      远程整机恢复（裸机还原用）
  sysos_backup remote-images <地址> [主机] [备份源] [凭据参数]       列出远程恢复点
  凭据参数：--host-id H --ca F --cert F --agent-key F --repo-key F（地址也可用 --addr 指定）

Web 控制台:
  sysos_backup web serve <仓库目录> [--addr 127.0.0.1:8080]          控制台（总览/快照/镜像/任务/调度/主机/设置）
        [--repo-pass-file 口令文件 | --repo-key-file 密钥文件]        加密仓库凭据（仓库启用静态加密时必填）
        [--mtls-addr :8443 --server-dir 服务目录]                    同进程启用 agent 接入与任务编排
                                                                     （主机页可签发凭据并下载 agent 接入包）

恢复点管理:
  sysos_backup delete <仓库目录> <快照ID>                           删除快照（块成孤儿，gc 后回收）
  sysos_backup image-delete <仓库目录> <镜像ID>                     删除镜像恢复点
  sysos_backup lock <仓库目录> <快照ID> --until 时间 | --unlock     锁定/解锁（删除保护，防勒索）
  sysos_backup gc <仓库目录> [-dry-run]                             回收孤儿块（勿与备份并发）

通用:
  sysos_backup verify <仓库目录> [快照ID]                           校验完整性（缺省校验全部块）
  sysos_backup stats <仓库目录>                                     仓库统计
  sysos_backup key-export <仓库目录> [-out 文件]                    导出仓库密钥（hex，务必离线保管）
  sysos_backup version                                              显示版本

加密仓库的命令（除 init 外）用 -pass-file <口令文件> 或 -key-file <密钥文件> 提供凭据；
两者只能取其一。口令文件即口令文本本身（去除首尾空白），密钥文件是 sysos_backup key-export
输出的 hex 文本。
`)
}

// parseCmdLine 解析命令行，允许选项写在位置参数之后（如 `verify <仓库> -pass-file F`）。
// Go 的 flag 包在第一个位置参数处即停止解析，直接用它会把后面的选项
// 当成位置参数静默忽略；这里把选项片段移到最前、位置参数放最后再交给 flag 包。
func parseCmdLine(fs *flag.FlagSet, args []string) error {
	isBool := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			isBool[f.Name] = true
		}
	})
	var ordered, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--": // 终止符：其后全部视为位置参数
			positional = append(positional, args[i+1:]...)
			i = len(args)
		case !strings.HasPrefix(a, "-") || a == "-" || strings.Contains(a, "="):
			if strings.HasPrefix(a, "-") && strings.Contains(a, "=") {
				ordered = append(ordered, a) // -flag=value 形式
			} else {
				positional = append(positional, a)
			}
		case isBool[strings.TrimLeft(a, "-")]:
			ordered = append(ordered, a) // 布尔开关，不取下个参数
		default: // 取值选项：连同它的值一起前移
			ordered = append(ordered, a)
			if i+1 < len(args) {
				i++
				ordered = append(ordered, args[i])
			}
		}
	}
	return fs.Parse(append(ordered, positional...))
}

// credFlags 承载 -pass-file / -key-file，并提供打开仓库的辅助方法。
type credFlags struct {
	passFile *string
	keyFile  *string
}

func addCredFlags(fs *flag.FlagSet) *credFlags {
	c := &credFlags{
		passFile: fs.String("pass-file", "", "口令文件（内容即口令，去除首尾空白）"),
		keyFile:  fs.String("key-file", "", "密钥文件（sysos_backup key-export 输出的 hex 文本）"),
	}
	return c
}

// credential 构造凭据；未提供任何文件时返回 (nil, nil)。
func (c *credFlags) credential() (*storage.Credential, error) {
	if *c.passFile != "" && *c.keyFile != "" {
		return nil, fmt.Errorf("-pass-file 与 -key-file 只能提供其一")
	}
	switch {
	case *c.keyFile != "":
		b, err := os.ReadFile(*c.keyFile)
		if err != nil {
			return nil, err
		}
		return storage.NewCredentialKey(strings.TrimSpace(string(b)))
	case *c.passFile != "":
		b, err := os.ReadFile(*c.passFile)
		if err != nil {
			return nil, err
		}
		return storage.NewCredentialPassphrase(strings.TrimSpace(string(b)))
	default:
		return nil, nil
	}
}

// open 打开仓库，按需解锁。
func (c *credFlags) open(root string) (*storage.Repo, error) {
	cred, err := c.credential()
	if err != nil {
		return nil, err
	}
	if cred == nil {
		return storage.Open(root)
	}
	return storage.OpenWithCredential(root, cred)
}

func fatalIf(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	crypto := fs.Bool("crypto", false, "启用静态加密（数据与快照元数据落盘前加密）")
	passFile := fs.String("pass-file", "", "口令文件（-crypto 时必填；口令自行定义，至少 8 字符）")
	cipher := fs.String("cipher", "aes-256-gcm", "加密算法: aes-256-gcm（默认）| chacha20-poly1305")
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup init <仓库目录> [-crypto -pass-file 口令文件] [-cipher 算法]")
	}
	if *crypto {
		if *passFile == "" {
			return fmt.Errorf("启用 -crypto 时必须提供 -pass-file（口令丢失即数据不可恢复）")
		}
		if !storage.ValidScheme(*cipher) || *cipher == "" {
			return fmt.Errorf("未知加密算法 %q（支持 aes-256-gcm / chacha20-poly1305）", *cipher)
		}
		b, err := os.ReadFile(*passFile)
		if err != nil {
			return err
		}
		repo, err := storage.InitEncryptedWithScheme(fs.Arg(0), strings.TrimSpace(string(b)), *cipher)
		if err != nil {
			return err
		}
		fmt.Printf("加密仓库已初始化: %s（算法 %s）\n", repo.Root(), repo.CryptoScheme())
		fmt.Println("务必离线保管口令，并用 `sysos_backup key-export` 导出密钥至少两份异地保存：口令与密钥任一丢失，数据将无法恢复。")
		fmt.Println("口令可随时用 `sysos_backup passwd` 修改（只换锁、不动数据）。")
		return nil
	}
	repo, err := storage.Init(fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Printf("仓库已初始化: %s\n", repo.Root())
	return nil
}

// cmdPasswd 修改加密仓库口令：用新口令重新包裹仓库密钥（数据不动）。
func cmdPasswd(args []string) error {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	newPassFile := fs.String("new-pass-file", "", "新口令文件（必填，至少 8 字符）")
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup passwd <仓库目录> -new-pass-file 新口令文件 [-pass-file 旧口令文件]")
	}
	if *newPassFile == "" {
		return fmt.Errorf("需要 -new-pass-file（新口令文件）")
	}
	repo, err := cred.open(fs.Arg(0)) // 旧凭据解锁
	if err != nil {
		return err
	}
	if !repo.Encrypted() {
		return fmt.Errorf("仓库未启用静态加密，没有可修改的口令（init -crypto 创建才有）")
	}
	nb, err := os.ReadFile(*newPassFile)
	if err != nil {
		return err
	}
	if err := repo.ChangePassphrase(strings.TrimSpace(string(nb))); err != nil {
		return err
	}
	fmt.Printf("仓库口令已修改: %s\n", repo.Root())
	fmt.Println("旧口令立即失效；数据与仓库密钥未变，无需重传任何内容。请离线保存新口令。")
	return nil
}

func cmdBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	tag := fs.String("tag", "", "备份标签（可选）")
	mode := fs.String("mode", "incremental", "备份模式: full 完全 / incremental 增量 / differential 累计增量")
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("用法: sysos_backup backup <仓库目录> <备份源目录> [-tag 标签] [-mode full|incremental|differential]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Printf("开始备份 %s -> %s\n", fs.Arg(1), repo.Root())

	// 长任务每 5 秒向 stderr 报一次进度；结束时的那次回调不打印，后面有汇总。
	start := time.Now()
	var lastPrint = start
	opts := backup.Options{Mode: *mode, Progress: func(p backup.Progress) {
		if p.Current == "" || time.Since(lastPrint) < 5*time.Second {
			return
		}
		lastPrint = time.Now()
		fmt.Fprintf(os.Stderr, "  进度: 已扫描 %d 个文件，读取 %s，新写入 %s，当前 %s\n",
			p.FilesScanned, human(p.BytesScanned), human(p.BytesUploaded), p.Current)
	}}
	snap, err := backup.BackupWith(repo, fs.Arg(1), *tag, opts)
	if err != nil {
		return err
	}
	s := snap.Stats
	fmt.Printf("备份完成 快照ID=%s 模式=%s 耗时=%s\n", snap.ID, modeLabel(snap.Mode), time.Since(start).Round(time.Millisecond))
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintf(w, "  文件总数\t%d（未变化 %d / 有变化 %d / 跳过 %d / 读取失败 %d）\n",
		s.FilesScanned, s.FilesUnchanged, s.FilesChanged, s.FilesSkipped, s.FilesErrored)
	fmt.Fprintf(w, "  数据块\t新增 %d / 复用 %d（零块 %s 未存储）\n", s.ChunksNew, s.ChunksReused, human(s.ZeroBytes))
	fmt.Fprintf(w, "  写入量\t%s（去重节省 %s）\n", human(s.BytesUploaded), human(s.BytesDedupSaved))
	fmt.Fprintf(w, "  实际落盘\t%s（压缩前 %s）\n", human(s.BytesStored), human(s.BytesUploaded))
	w.Flush()

	if len(snap.Errors) > 0 {
		// 这些文件在刚生成的恢复点里是缺失的，必须让使用者看见。
		fmt.Fprintf(os.Stderr, "\n警告: 有 %d 个条目未能备份，它们不包含在本次恢复点中:\n", len(snap.Errors))
		const maxShown = 20
		for i, e := range snap.Errors {
			if i == maxShown {
				fmt.Fprintf(os.Stderr, "  …… 其余 %d 条略\n", len(snap.Errors)-maxShown)
				break
			}
			fmt.Fprintf(os.Stderr, "  - %s: %s\n", e.Path, e.Err)
		}
	}
	return nil
}

func cmdSnapshots(args []string) error {
	fs := flag.NewFlagSet("snapshots", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup snapshots <仓库目录>")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	list, err := repo.ListSnapshots()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("（仓库为空，尚无恢复点）")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "快照ID\t时间\t主机\t模式\t标签\t文件数\t读取失败\t原始大小")
	for _, s := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
			s.ID, time.Unix(0, s.Time).Format("2006-01-02 15:04:05"), s.Host, modeLabel(s.Mode), s.Tag, s.Files, s.FileErrors, human(s.RawSize))
	}
	w.Flush()
	return nil
}

func cmdRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("用法: sysos_backup restore <仓库目录> <快照ID> [目标目录]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	dest := ""
	if fs.NArg() >= 3 {
		dest = fs.Arg(2)
	}
	if dest == "" {
		dest = filepath.Join(".", "restore-"+fs.Arg(1))
	}
	start := time.Now()
	files, bytes, err := backup.Restore(repo, fs.Arg(1), dest)
	if err != nil {
		return err
	}
	fmt.Printf("恢复完成 %d 个文件（%s）到 %s，耗时 %s\n", files, human(bytes), dest, time.Since(start).Round(time.Millisecond))
	return nil
}

// cmdImageBackup 整机镜像备份。
func cmdImageBackup(args []string) error {
	fs := flag.NewFlagSet("image-backup", flag.ExitOnError)
	tag := fs.String("tag", "", "镜像标签（可选）")
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("用法: sysos_backup image-backup <仓库目录> <磁盘|镜像文件> [-tag 标签]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Printf("开始镜像备份 %s -> %s\n", fs.Arg(1), repo.Root())

	start := time.Now()
	var lastPrint = start
	opts := image.Options{Progress: func(p image.Progress) {
		if time.Since(lastPrint) < 5*time.Second {
			return
		}
		lastPrint = time.Now()
		fmt.Fprintf(os.Stderr, "  进度: 已读取 %s，新写入 %s\n", human(p.BytesRead), human(p.BytesUploaded))
	}}
	meta, err := image.Backup(repo, fs.Arg(1), *tag, opts)
	if err != nil {
		return err
	}
	s := meta.Stats
	fmt.Printf("镜像备份完成 镜像ID=%s 耗时=%s\n", meta.ID, time.Since(start).Round(time.Millisecond))
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	layout := meta.Layout
	fmt.Fprintf(w, "  磁盘\t%s（扇区 %d B，布局 %s）\n", human(meta.DiskSize), meta.SectorSize, layout.Style)
	for _, p := range layout.Partitions {
		col := ""
		if p.Collector != "" {
			col = "（" + p.Collector + "）"
		}
		fmt.Fprintf(w, "    分区 %d\t[%s, %s) %s%s%s\n", p.Index, human(p.StartByte), human(p.EndByte), p.Type, extMark(p.Extended), col)
	}
	if layout.FullDiskScan {
		fmt.Fprintf(w, "  布局\t不可靠（无表/扩展 MBR/损坏），已退化为全盘扫描\n")
	}
	fmt.Fprintf(w, "  采集\t读取 %s / 跳过空隙 %s / 跳过空闲簇 %s / 零块 %s\n",
		human(s.BytesRead), human(s.SkippedGapBytes), human(s.SkippedFreeBytes), human(s.ZeroBytes))
	fmt.Fprintf(w, "  数据块\t新增 %d / 复用 %d\n", s.ChunksNew, s.ChunksReused)
	fmt.Fprintf(w, "  写入量\t%s（去重节省 %s）\n", human(s.BytesUploaded), human(s.BytesDedupSaved))
	fmt.Fprintf(w, "  实际落盘\t%s（压缩前 %s）\n", human(s.BytesStored), human(s.BytesUploaded))
	w.Flush()
	for _, n := range meta.Notes {
		fmt.Fprintln(os.Stderr, "  注记:", n)
	}
	return nil
}

func extMark(extended bool) string {
	if extended {
		return "（扩展，随全盘扫描采集）"
	}
	return ""
}

// cmdImages 列出镜像恢复点。
func cmdImages(args []string) error {
	fs := flag.NewFlagSet("images", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup images <仓库目录>")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	list, err := repo.ListImages()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("（仓库中尚无镜像恢复点）")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "镜像ID\t时间\t主机\t标签\t磁盘\t布局\t有效数据")
	for _, m := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			m.ID, time.Unix(0, m.Time).Format("2006-01-02 15:04:05"), m.Host, m.Tag,
			human(m.DiskSize), m.Layout.Style, human(m.ImageExtentsBytes()))
	}
	w.Flush()
	return nil
}

// cmdImageRestore 恢复镜像到磁盘/文件。
func cmdImageRestore(args []string) error {
	fs := flag.NewFlagSet("image-restore", flag.ExitOnError)
	zeroFill := fs.Bool("zero-fill", false, "显式清零分区内未存储区域（默认 thin 写入）")
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 3 {
		return fmt.Errorf("用法: sysos_backup image-restore <仓库目录> <镜像ID> <磁盘|文件> [-zero-fill]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Printf("开始镜像恢复 %s -> %s\n", fs.Arg(1), fs.Arg(2))
	start := time.Now()
	written, err := image.Restore(repo, fs.Arg(1), fs.Arg(2), image.RestoreOptions{ZeroFill: *zeroFill})
	if err != nil {
		return err
	}
	fmt.Printf("镜像恢复完成 写入 %s 到 %s，耗时 %s\n", human(written), fs.Arg(2), time.Since(start).Round(time.Millisecond))
	fmt.Println("提示：恢复出的是磁盘字节与分区结构，确认\"能启动\"请按裸机恢复清单处理引导（BCD/GRUB）。")
	return nil
}

// cmdImageVerify 校验镜像完整性：逐块读取并重算 SHA-256（加密仓库同时校验 GCM）。
func cmdImageVerify(args []string) error {
	fs := flag.NewFlagSet("image-verify", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup image-verify <仓库目录> [镜像ID]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	start := time.Now()
	var results []*image.VerifyResult
	if fs.NArg() >= 2 {
		r, err := image.Verify(repo, fs.Arg(1), nil)
		if err != nil {
			return err
		}
		results = []*image.VerifyResult{r}
	} else {
		results, err = image.VerifyAll(repo, nil)
		if err != nil {
			return err
		}
	}
	if len(results) == 0 {
		fmt.Println("（仓库中尚无镜像）")
		return nil
	}
	bad := 0
	for _, r := range results {
		status := "完好"
		if !r.OK() {
			status = fmt.Sprintf("异常（%d 块问题）", len(r.Problems))
			bad++
		}
		fmt.Printf("镜像 %s：块引用 %d，校验通过 %d，%s\n", r.ImageID, r.Refs, r.Verified, status)
		for _, p := range r.Problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
	}
	fmt.Printf("校验完成，耗时 %s\n", time.Since(start).Round(time.Millisecond))
	if bad > 0 {
		return fmt.Errorf("有 %d 个镜像校验未通过", bad)
	}
	return nil
}

// cmdDelete 删除一个快照恢复点（块成为孤儿，gc 后才物理回收）。
func cmdDelete(args []string) error {
	fs := flag.NewFlagSet("delete", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("用法: sysos_backup delete <仓库目录> <快照ID>")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	if err := repo.DeleteSnapshot(fs.Arg(1)); err != nil {
		return err
	}
	fmt.Printf("快照 %s 已删除。其引用的块成为孤儿块——运行 `gc` 才会物理回收空间；\n", fs.Arg(1))
	fmt.Println("在回收之前数据仍在盘上，误删可及时止损。")
	return nil
}

// cmdLock 锁定/解锁快照（删除保护）：锁定期内拒绝删除与保留裁剪。
func cmdLock(args []string) error {
	fs := flag.NewFlagSet("lock", flag.ExitOnError)
	until := fs.String("until", "", "锁定至（2006-01-02 或 2006-01-02 15:04）")
	unlock := fs.Bool("unlock", false, "解除锁定")
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("用法: sysos_backup lock <仓库目录> <快照ID> [--until 时间 | --unlock]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	if *unlock {
		if err := repo.UnlockSnapshot(fs.Arg(1)); err != nil {
			return err
		}
		fmt.Printf("快照 %s 已解锁。\n", fs.Arg(1))
		return nil
	}
	t, err := parseLockTime(*until)
	if err != nil {
		return err
	}
	if err := repo.LockSnapshot(fs.Arg(1), t); err != nil {
		return err
	}
	fmt.Printf("快照 %s 已锁定至 %s；锁定期内删除与保留裁剪都会被拒绝。\n",
		fs.Arg(1), t.Format("2006-01-02 15:04:05"))
	return nil
}

// parseLockTime 解析锁定到期时间：日期视为当天 23:59:59；必须是未来时刻。
func parseLockTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("需要 --until 时间（2006-01-02 或 2006-01-02 15:04），或用 --unlock 解锁")
	}
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02"} {
		t, err := time.ParseInLocation(layout, s, time.Local)
		if err != nil {
			continue
		}
		if layout == "2006-01-02" {
			t = t.Add(24*time.Hour - time.Second)
		}
		if !t.After(time.Now()) {
			return time.Time{}, fmt.Errorf("锁定到期时间必须晚于当前时间")
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("时间格式非法: %q（示例: 2027-01-01 或 \"2027-01-01 12:00\"）", s)
}

// cmdImageDelete 删除一个镜像恢复点（语义同 delete）。
func cmdImageDelete(args []string) error {
	fs := flag.NewFlagSet("image-delete", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("用法: sysos_backup image-delete <仓库目录> <镜像ID>")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	if err := repo.DeleteImage(fs.Arg(1)); err != nil {
		return err
	}
	fmt.Printf("镜像 %s 已删除。运行 `gc` 回收其孤儿块。\n", fs.Arg(1))
	return nil
}

// cmdGC 回收孤儿块（mark-and-sweep）。
func cmdGC(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "只统计不删除")
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup gc <仓库目录> [-dry-run]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Println("注意：GC 不得与备份并发运行；请先确认没有进行中的备份任务。")
	start := time.Now()
	res, err := repo.GC(storage.GCOptions{DryRun: *dryRun})
	if err != nil {
		return err
	}
	verb := "可回收"
	if !*dryRun {
		verb = "已回收"
	}
	fmt.Printf("%s 孤儿块 %d 个，共 %s（扫描块文件 %d 个），耗时 %s\n",
		verb, res.Orphans, human(res.FreedBytes), res.Scanned, time.Since(start).Round(time.Millisecond))
	if *dryRun && res.Orphans > 0 {
		fmt.Println("去掉 -dry-run 执行实际回收。")
	}
	for _, d := range res.Details {
		fmt.Printf("  %s\n", d)
	}
	return nil
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup verify <仓库目录> [快照ID]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	var res *storage.VerifyResult
	if fs.NArg() >= 2 {
		res, err = repo.VerifySnapshot(fs.Arg(1))
	} else {
		res, err = repo.VerifyAll()
	}
	if err != nil {
		return err
	}
	fmt.Printf("校验完成: 检查 %d 块，缺失 %d，损坏 %d\n", res.Checked, res.Missing, res.Corrupt)
	const maxShown = 20
	for i, d := range res.Details {
		if i == maxShown {
			fmt.Printf("  …… 其余 %d 条略\n", len(res.Details)-maxShown)
			break
		}
		fmt.Println("  -", d)
	}
	if !res.OK() {
		os.Exit(1)
	}
	return nil
}

func cmdStats(args []string) error {
	fs := flag.NewFlagSet("stats", flag.ExitOnError)
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup stats <仓库目录>")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	st, err := repo.Stats()
	if err != nil {
		return err
	}
	list, err := repo.ListSnapshots()
	if err != nil {
		return err
	}
	var raw int64
	for _, s := range list {
		raw += s.RawSize
	}
	fmt.Printf("仓库: %s", repo.Root())
	if repo.Encrypted() {
		fmt.Print("（已启用静态加密）")
	}
	fmt.Println()
	fmt.Printf("  块数: %d，落盘占用: %s\n", st.Chunks, human(st.DiskBytes))
	if st.TempFiles > 0 {
		fmt.Printf("  残留临时文件: %d 个，占用 %s（写入中断遗留，未被任何快照引用）\n", st.TempFiles, human(st.TempBytes))
	}
	fmt.Printf("  恢复点: %d 个，逻辑数据量: %s\n", len(list), human(raw))
	if st.DiskBytes > 0 && raw > st.DiskBytes {
		fmt.Printf("  综合缩减比: %.1f : 1\n", float64(raw)/float64(st.DiskBytes))
	}
	return nil
}

// remoteFlags 承载远程命令的公共凭据。
type remoteFlags struct {
	addr     string
	caFile   *string
	certFile *string
	keyFile  *string
	repoKey  *string
	hostID   *string
}

func addRemoteFlags(fs *flag.FlagSet, r *remoteFlags) {
	r.caFile = fs.String("ca", "", "服务端 CA 证书（PEM）")
	r.certFile = fs.String("cert", "", "本机 agent 证书（PEM）")
	r.keyFile = fs.String("agent-key", "", "本机 agent 私钥（PEM）")
	r.repoKey = fs.String("repo-key", "", "仓库密钥文件（hex，服务端管理端导出）")
	r.hostID = fs.String("host-id", "", "本机标识（须与 agent 证书 CN 一致；缺省取主机名）")
}

// dialAgent 按凭据拨号到服务端，返回客户端、主机标识与仓库密钥。
// loadAgentCreds 读取凭据并解析主机标识（不拨号）。
// hostID 缺省取 agent 证书 CN（与签发时一致，避免手滑），再次退化为系统主机名。
func loadAgentCreds(r *remoteFlags) (hostID string, certPEM, keyPEM, caPEM, key []byte, err error) {
	if r.caFile == nil || r.certFile == nil || r.keyFile == nil || r.repoKey == nil {
		return "", nil, nil, nil, nil, fmt.Errorf("远程命令需要 --ca/--cert/--agent-key/--repo-key")
	}
	if caPEM, err = os.ReadFile(*r.caFile); err != nil {
		return
	}
	if certPEM, err = os.ReadFile(*r.certFile); err != nil {
		return
	}
	if keyPEM, err = os.ReadFile(*r.keyFile); err != nil {
		return
	}
	keyHex, err := os.ReadFile(*r.repoKey)
	if err != nil {
		return
	}
	key, err = hex.DecodeString(strings.TrimSpace(string(keyHex)))
	if err != nil || len(key) != storage.KeyLen {
		return "", nil, nil, nil, nil, fmt.Errorf("仓库密钥须为 %d 字节 hex（sysos_backup key-export 的输出）", storage.KeyLen)
	}
	if r.hostID != nil {
		hostID = *r.hostID
	}
	if hostID == "" {
		if block, _ := pem.Decode(certPEM); block != nil {
			if cert, perr := x509.ParseCertificate(block.Bytes); perr == nil && cert.Subject.CommonName != "" {
				hostID = cert.Subject.CommonName
			}
		}
	}
	if hostID == "" {
		hostID, _ = os.Hostname()
	}
	return hostID, certPEM, keyPEM, caPEM, key, nil
}

func (r *remoteFlags) dialAgent() (*agentclient.Client, string, []byte, error) {
	hostID, certPEM, keyPEM, caPEM, key, err := loadAgentCreds(r)
	if err != nil {
		return nil, "", nil, err
	}
	c, err := agentclient.Dial(r.addr, hostID, certPEM, keyPEM, caPEM)
	if err != nil {
		return nil, "", nil, err
	}
	return c, hostID, key, nil
}

// cmdAgent 常驻 agent 守护进程：连接服务端、接收派发任务、执行并回传。
// 断线自动重连（systemd 重启策略之外的第一道保险）。
func cmdAgent(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("用法: sysos_backup agent run <地址> [凭据参数] [--retry 5s] [--rate-limit 512KB]")
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("agent run", flag.ExitOnError)
		r := &remoteFlags{}
		addRemoteFlags(fs, r)
		addr := fs.String("addr", "", "服务端地址 host:port（缺省取第一个位置参数）")
		retry := fs.Duration("retry", 5*time.Second, "断线重连间隔")
		rateLimit := fs.String("rate-limit", "", "传输限速（如 512KB、10MB；缺省不限速；任务级限速可覆盖）")
		if err := parseCmdLine(fs, args[1:]); err != nil {
			return err
		}
		positional := fs.Args()
		if *addr == "" && len(positional) >= 1 {
			*addr = positional[0]
			positional = positional[1:]
		}
		if *addr == "" {
			return fmt.Errorf("用法: sysos_backup agent run <地址> [--host-id H --ca F --cert F --agent-key F --repo-key F] [--rate-limit 512KB]")
		}
		r.addr = *addr
		hostID, certPEM, keyPEM, caPEM, key, err := loadAgentCreds(r)
		if err != nil {
			return err
		}
		rate, err := parseRateLimit(*rateLimit)
		if err != nil {
			return err
		}
		fmt.Printf("agent 启动: 主机=%s 服务端=%s 限速=%s\n", hostID, *addr, rateLabel(rate))
		for {
			c, derr := agentclient.DialAgent(*addr, hostID, certPEM, keyPEM, caPEM)
			if derr != nil {
				fmt.Fprintf(os.Stderr, "连接服务端失败: %v（%s 后重试）\n", derr, *retry)
				time.Sleep(*retry)
				continue
			}
			rerr := agentd.Run(c, hostID, key, rate)
			c.Close()
			if rerr == nil {
				return nil
			}
			fmt.Fprintf(os.Stderr, "agent 连接中断: %v（%s 后重连）\n", rerr, *retry)
			time.Sleep(*retry)
		}
	default:
		return fmt.Errorf("用法: sysos_backup agent run <地址> [凭据参数]")
	}
}

func cmdServer(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("用法: sysos_backup server <run|add-host> ...")
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("server run", flag.ExitOnError)
		addr := fs.String("addr", ":8443", "监听地址")
		allow := fs.String("allow", "", "允许接入的主机 ID（逗号分隔；缺省不限制）")
		dir := fs.String("dir", "", "服务目录（缺省取位置参数）")
		adminAddr := fs.String("admin-addr", "", "管理 API 监听地址（如 127.0.0.1:8081；空=不启动）")
		if err := parseCmdLine(fs, args[1:]); err != nil {
			return err
		}
		target := fs.Arg(0)
		if target == "" {
			target = *dir
		}
		if target == "" {
			return fmt.Errorf("用法: sysos_backup server run <服务目录> [--addr :8443]")
		}
		var hosts []string
		for _, h := range strings.Split(*allow, ",") {
			if strings.TrimSpace(h) != "" {
				hosts = append(hosts, strings.TrimSpace(h))
			}
		}
		srv, err := server.New(server.Config{Dir: target, AllowedHosts: hosts, AdminAddr: *adminAddr})
		if err != nil {
			return err
		}
		fmt.Printf("备份服务端启动: %s（数据目录 %s）\n", *addr, target)
		fmt.Println("提示：首次启动已自动生成 CA 与服务端证书；用 `sysos_backup server add-host` 为主机签发 agent 证书。")
		return srv.ListenAndServe(*addr)

	case "keygen":
		fs := flag.NewFlagSet("server keygen", flag.ExitOnError)
		out := fs.String("out", "", "输出文件（缺省打印到 stdout 并写入服务目录 team.key）")
		phraseFile := fs.String("phrase-file", "", "用自定义口令派生密钥（scrypt）；缺省为随机密钥（推荐）")
		if err := parseCmdLine(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("用法: sysos_backup server keygen <服务目录> [--out 文件] [--phrase-file 口令文件]")
		}
		var key []byte
		if *phraseFile != "" {
			pb, err := os.ReadFile(*phraseFile)
			if err != nil {
				return err
			}
			phrase := strings.TrimSpace(string(pb))
			if len([]rune(phrase)) < 8 {
				return fmt.Errorf("口令至少 8 个字符")
			}
			// 口令派生：随机盐 + scrypt（与仓库 repokey 同一 KDF 参数）。
			salt := make([]byte, 32)
			if _, err := rand.Read(salt); err != nil {
				return err
			}
			key, err = scrypt.Key([]byte(phrase), salt, 32768, 8, 1, storage.KeyLen)
			if err != nil {
				return err
			}
		} else {
			key = make([]byte, storage.KeyLen)
			if _, err := rand.Read(key); err != nil {
				return err
			}
		}
		hexKey := hex.EncodeToString(key)
		target := *out
		if target == "" {
			target = filepath.Join(fs.Arg(0), "team.key")
		}
		if err := os.WriteFile(target, []byte(hexKey+"\n"), 0o600); err != nil {
			return err
		}
		fmt.Printf("团队仓库密钥已写入 %s（权限 0600）\n", target)
		if *phraseFile != "" {
			fmt.Println("本密钥由自定义口令派生。注意：分发出去的 team.key 文件本身就是秘密——")
			fmt.Println("拿到文件即可解密，口令只在派生这一步起作用；安全强度取决于文件保管。")
		}
		fmt.Println("该密钥用于远程备份的端到端加密：分发到所有 agent（--repo-key），一旦丢失，全部远程备份不可恢复。")
		fmt.Println("请离线保存至少一份；不要提交到代码仓库。")
		return nil

	case "add-host":
		fs := flag.NewFlagSet("server add-host", flag.ExitOnError)
		out := fs.String("out", ".", "输出目录（agent 证书存放处）")
		if err := parseCmdLine(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("用法: sysos_backup server add-host <服务目录> <主机ID> [--out 目录]")
		}
		srv, err := server.New(server.Config{Dir: fs.Arg(0)})
		if err != nil {
			return err
		}
		pair, err := srv.IssueHostKey(fs.Arg(1))
		if err != nil {
			return err
		}
		if err := os.MkdirAll(*out, 0o755); err != nil {
			return err
		}
		caPEM, err := os.ReadFile(filepath.Join(fs.Arg(0), "ca.pem"))
		if err != nil {
			return err
		}
		files := map[string][]byte{
			"agent-cert.pem": pair.CertPEM,
			"agent-key.pem":  pair.KeyPEM,
			"server-ca.pem":  caPEM,
		}
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(*out, name), data, 0o600); err != nil {
				return err
			}
		}
		fmt.Printf("已为 %q 签发证书：%s/{agent-cert.pem, agent-key.pem, server-ca.pem}\n", fs.Arg(1), *out)
		fmt.Println("提醒：agent 目录请妥善保管（含私钥）；仓库密钥另行用 key-export 导出并离线保存。")
		return nil

	default:
		return fmt.Errorf("用法: sysos_backup server <run|add-host> ...")
	}
}

func cmdRemoteBackup(args []string) error {
	fs := flag.NewFlagSet("remote-backup", flag.ExitOnError)
	tag := fs.String("tag", "", "备份标签（可选）")
	mode := fs.String("mode", "incremental", "备份模式: full 完全 / incremental 增量 / differential 累计增量")
	r := &remoteFlags{}
	addRemoteFlags(fs, r)
	addr := fs.String("addr", "", "服务端地址 host:port（缺省取第一个位置参数）")
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	positional := fs.Args()
	if *addr == "" && len(positional) >= 1 {
		*addr = positional[0]
		positional = positional[1:]
	}
	if *addr == "" || len(positional) < 1 {
		return fmt.Errorf("用法: sysos_backup remote-backup <地址> <备份源目录> [--tag T] [--host-id H --ca F --cert F --agent-key F --repo-key F]")
	}
	r.addr = *addr
	c, hostID, key, err := r.dialAgent()
	if err != nil {
		return err
	}
	defer c.Close()
	sourceAbs, err := filepath.Abs(positional[0])
	if err != nil {
		return err
	}
	repo, err := agentclient.NewRemoteRepository(c, key, hostID, sourceAbs)
	if err != nil {
		return err
	}
	fmt.Printf("开始远程备份 %s -> %s（%s）\n", positional[0], r.addr, hostID)
	start := time.Now()
	snap, err := backup.BackupWith(repo, positional[0], *tag, backup.Options{Host: hostID, Mode: *mode})
	if err != nil {
		return err
	}
	printBackupSummary(snap, start)
	return nil
}

// modeLabel 把备份模式映射为展示文本。
func modeLabel(mode string) string {
	switch mode {
	case "full":
		return "完全备份"
	case "differential":
		return "累计增量"
	default:
		return "增量备份"
	}
}

// parseRateLimit 解析限速文本：纯数字 = 字节；支持 KB/MB/GB 后缀；
// 空或 0 = 不限速。
func parseRateLimit(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	up := strings.ToUpper(s)
	mult := int64(1)
	switch {
	case strings.HasSuffix(up, "KB"):
		mult, up = 1024, strings.TrimSpace(up[:len(up)-2])
	case strings.HasSuffix(up, "MB"):
		mult, up = 1024*1024, strings.TrimSpace(up[:len(up)-2])
	case strings.HasSuffix(up, "GB"):
		mult, up = 1024*1024*1024, strings.TrimSpace(up[:len(up)-2])
	}
	f, err := strconv.ParseFloat(up, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("限速格式非法: %q（示例: 512KB、10MB、0）", s)
	}
	return int64(f * float64(mult)), nil
}

// rateLabel 限速展示文本。
func rateLabel(bps int64) string {
	if bps <= 0 {
		return "不限速"
	}
	return human(bps) + "/s"
}

// cmdRemoteImageRestore 以一次性 agent 身份恢复远程镜像：
// 裸机还原（任意启动 U 盘）等场景下，无需常驻 agent 也能把服务端镜像
// 回写到本机磁盘。与派发到 agent 的 image-restore 任务走同一引擎。
func cmdRemoteImageRestore(args []string) error {
	fs := flag.NewFlagSet("remote-image-restore", flag.ExitOnError)
	zeroFill := fs.Bool("zero-fill", false, "显式清零分区内未存储区域（默认 thin 写入）")
	r := &remoteFlags{}
	addRemoteFlags(fs, r)
	addr := fs.String("addr", "", "服务端地址 host:port（缺省取第一个位置参数）")
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	positional := fs.Args()
	if *addr == "" && len(positional) >= 1 {
		*addr = positional[0]
		positional = positional[1:]
	}
	if *addr == "" || len(positional) < 2 {
		return fmt.Errorf("用法: sysos_backup remote-image-restore <地址> <镜像ID> <磁盘|文件> [-zero-fill] [凭据参数]")
	}
	r.addr = *addr
	c, hostID, key, err := r.dialAgent()
	if err != nil {
		return err
	}
	defer c.Close()
	repo, err := agentclient.NewRemoteRepository(c, key, hostID, "")
	if err != nil {
		return err
	}
	fmt.Printf("开始远程镜像恢复 %s -> %s（%s）\n", positional[1], positional[2], hostID)
	start := time.Now()
	written, err := image.Restore(repo, positional[1], positional[2], image.RestoreOptions{ZeroFill: *zeroFill})
	if err != nil {
		return err
	}
	fmt.Printf("远程镜像恢复完成 写入 %s 到 %s，耗时 %s\n", human(written), positional[2], time.Since(start).Round(time.Millisecond))
	fmt.Println("提示：恢复出的是磁盘字节与分区结构，引导修复见 docs/recovery.md §3.3。")
	return nil
}

func cmdRemoteRestore(args []string) error {
	fs := flag.NewFlagSet("remote-restore", flag.ExitOnError)
	r := &remoteFlags{}
	addRemoteFlags(fs, r)
	addr := fs.String("addr", "", "服务端地址 host:port（缺省取第一个位置参数）")
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	positional := fs.Args()
	if *addr == "" && len(positional) >= 1 {
		*addr = positional[0]
		positional = positional[1:]
	}
	if *addr == "" || len(positional) < 2 {
		return fmt.Errorf("用法: sysos_backup remote-restore <地址> <快照ID> <目标目录> [--host-id H --ca F --cert F --agent-key F --repo-key F]")
	}
	r.addr = *addr
	c, hostID, key, err := r.dialAgent()
	if err != nil {
		return err
	}
	defer c.Close()
	repo, err := agentclient.NewRemoteRepository(c, key, hostID, "")
	if err != nil {
		return err
	}
	start := time.Now()
	files, bytes, err := backup.Restore(repo, positional[0], positional[1])
	if err != nil {
		return err
	}
	fmt.Printf("远程恢复完成 %d 个文件（%s）到 %s，耗时 %s\n", files, human(bytes), positional[1], time.Since(start).Round(time.Millisecond))
	return nil
}

func cmdRemoteImages(args []string) error {
	fs := flag.NewFlagSet("remote-images", flag.ExitOnError)
	r := &remoteFlags{}
	addRemoteFlags(fs, r)
	addr := fs.String("addr", "", "服务端地址 host:port（缺省取第一个位置参数）")
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	positional := fs.Args()
	if *addr == "" && len(positional) >= 1 {
		*addr = positional[0]
		positional = positional[1:]
	}
	if *addr == "" {
		return fmt.Errorf("用法: sysos_backup remote-images <地址> [主机] [备份源] [--host-id H --ca F --cert F --agent-key F --repo-key F]")
	}
	r.addr = *addr
	hostID, source := "", ""
	if len(positional) >= 1 {
		hostID = positional[0]
	}
	if len(positional) >= 2 {
		source = positional[1]
	}
	c, derivedHost, _, err := r.dialAgent()
	if err != nil {
		return err
	}
	defer c.Close()
	if hostID == "" {
		hostID = derivedHost // 缺省用证书 CN 派生的主机标识
	}
	entries, err := c.List(hostID, source)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Println("（没有匹配的恢复点）")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "快照ID	时间	主机	标签	文件数	原始大小")
	for _, e := range entries {
		fmt.Fprintf(w, "%s	%s	%s	%s	%d	%s\n",
			e.ID, time.Unix(0, e.Time).Format("2006-01-02 15:04:05"), e.Host, e.Tag, e.Files, human(e.RawSize))
	}
	w.Flush()
	return nil
}

// printBackupSummary 打印备份汇总（本地与远程共用）。
func printBackupSummary(snap *storage.Snapshot, start time.Time) {
	s := snap.Stats
	fmt.Printf("备份完成 快照ID=%s 模式=%s 耗时=%s\n", snap.ID, modeLabel(snap.Mode), time.Since(start).Round(time.Millisecond))
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintf(w, "  文件总数\t%d（未变化 %d / 有变化 %d / 跳过 %d / 读取失败 %d）\n",
		s.FilesScanned, s.FilesUnchanged, s.FilesChanged, s.FilesSkipped, s.FilesErrored)
	fmt.Fprintf(w, "  数据块\t新增 %d / 复用 %d（零块 %s 未存储）\n", s.ChunksNew, s.ChunksReused, human(s.ZeroBytes))
	fmt.Fprintf(w, "  写入量\t%s（去重节省 %s）\n", human(s.BytesUploaded), human(s.BytesDedupSaved))
	fmt.Fprintf(w, "  实际落盘\t%s（压缩前 %s）\n", human(s.BytesStored), human(s.BytesUploaded))
	w.Flush()
	if len(snap.Errors) > 0 {
		fmt.Fprintf(os.Stderr, "\n警告: 有 %d 个条目未能备份，它们不包含在本次恢复点中:\n", len(snap.Errors))
		const maxShown = 20
		for i, e := range snap.Errors {
			if i == maxShown {
				fmt.Fprintf(os.Stderr, "  …… 其余 %d 条略\n", len(snap.Errors)-maxShown)
				break
			}
			fmt.Fprintf(os.Stderr, "  - %s: %s\n", e.Path, e.Err)
		}
	}
}

func cmdWeb(args []string) error {
	fs := flag.NewFlagSet("web", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "监听地址")
	passFile := fs.String("password-file", "", "控制台口令文件（缺省使用 <仓库目录>/web-password，不存在则生成）")
	mtlsAddr := fs.String("mtls-addr", "", "内置 agent 接入服务监听地址（如 :8443；空=不启用）")
	serverDir := fs.String("server-dir", "", "agent 接入服务目录（CA/证书/团队密钥/索引；启用 --mtls-addr 时必填）")
	repoPassFile := fs.String("repo-pass-file", "", "加密仓库的口令文件（仓库启用静态加密时必填）")
	repoKeyFile := fs.String("repo-key-file", "", "加密仓库的密钥文件（-repo-pass-file 的替代，二选一）")
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup web serve <仓库目录> [--addr :8080] [--mtls-addr :8443 --server-dir 目录]")
	}
	dir := fs.Arg(0)
	if dir == "serve" {
		if fs.NArg() < 2 {
			return fmt.Errorf("用法: sysos_backup web serve <仓库目录> [--addr :8080]")
		}
		dir = fs.Arg(1)
	}
	// 内置 mTLS 服务（agent 编排）：与控制台同进程，目录必须独立
	// （仓库与 blobstore 都在 data/ 下存块，编码不同，不能混用）。
	var agentSrv *server.Server
	if *mtlsAddr != "" {
		if *serverDir == "" {
			return fmt.Errorf("启用 --mtls-addr 时必须用 --server-dir 指定 agent 服务目录（与仓库目录分开）")
		}
		asrv, err := server.New(server.Config{Dir: *serverDir, HostName: "localhost"})
		if err != nil {
			return err
		}
		mlLn, err := net.Listen("tcp", *mtlsAddr)
		if err != nil {
			return err
		}
		agentSrv = asrv
		go agentSrv.Serve(mlLn)
		fmt.Printf("agent 接入服务启动: %s（服务目录 %s）\n", *mtlsAddr, *serverDir)
		fmt.Println("在控制台「主机」页签发凭据并下载 agent 接入包；团队密钥位于服务目录 team.key（首次接入自动生成，请离线保存）。")
	}
	srv, err := webserver.New(webserver.Config{
		RepoDir: dir, Addr: *addr, PasswordFile: *passFile,
		RepoPassFile: *repoPassFile, RepoKeyFile: *repoKeyFile,
		AgentServer: agentSrv, MTLSAddr: *mtlsAddr,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Web 控制台启动: http://%s（仓库 %s）\n", *addr, dir)
	fmt.Println("浏览器打开上述地址即可登录；口令见仓库目录下的 web-password（权限 0600）。")

	// 优雅退出：收到 SIGINT/SIGTERM 后停止调度并排空在途请求（systemd 停服友好）。
	srv.Start()
	defer srv.Stop()
	httpSrv := &http.Server{Addr: *addr, Handler: srv.Handler()}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func cmdKeyExport(args []string) error {
	fs := flag.NewFlagSet("key-export", flag.ExitOnError)
	out := fs.String("out", "", "输出文件（缺省打印到 stdout）")
	cred := addCredFlags(fs)
	if err := parseCmdLine(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: sysos_backup key-export <仓库目录> [-out 文件]")
	}
	repo, err := cred.open(fs.Arg(0))
	if err != nil {
		return err
	}
	credOut, err := cred.credential()
	if err != nil {
		return err
	}
	key, err := repo.ExportKey(credOut)
	if err != nil {
		return err
	}
	if *out == "" {
		fmt.Println(key)
		fmt.Fprintln(os.Stderr, "请把以上密钥按敏感介质离线保存（建议至少两份异地）：密钥或口令丢失，数据将无法恢复。")
		return nil
	}
	if err := os.WriteFile(*out, []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Printf("密钥已写入 %s（权限 0600）。请离线保存至少两份：密钥或口令丢失，数据将无法恢复。\n", *out)
	return nil
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
