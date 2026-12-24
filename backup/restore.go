package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"sysos_backup/storage"
)

// Restore 把快照 id 恢复到 dest 目录，返回恢复的文件数与字节数。
func Restore(repo Repository, id, dest string) (int, int64, error) {
	return RestoreWith(repo, id, dest, nil)
}

// RestoreWith 与 Restore 相同，但带进度回调（每个文件完成后调用，
// 参数为已恢复文件数与总文件数；cb 可为 nil）。
func RestoreWith(repo Repository, id, dest string, cb func(done, total int64)) (int, int64, error) {
	snap, err := repo.LoadSnapshot(id)
	if err != nil {
		return 0, 0, err
	}
	return RestoreSnapshotWith(repo, snap, dest, cb)
}

// RestoreSnapshot 把快照恢复到 dest 目录（无进度回调）。
//
// 快照元数据视为不可信输入（可能来自被篡改的文件或网络），因此：
//   - 每个路径都必须落在 dest 之内：拒绝绝对路径与任何 ".." 分量；
//     在 Windows 上还拒绝会被系统重新解释的文件名（反斜杠、冒号、保留设备名等）；
//   - dest 之下已存在的符号链接、目录联接一律拒绝写入，防止穿越到 dest 之外；
//   - 文件先写入同目录临时文件，写完再 rename：恢复中途失败不会留下被截断的半截文件，
//     也不会破坏目标位置上原有的完整文件。
//
// 遇到块缺失/损坏或不安全路径时立即中止并报错。
func RestoreSnapshot(repo Repository, snap *storage.Snapshot, dest string) (int, int64, error) {
	return RestoreSnapshotWith(repo, snap, dest, nil)
}

// RestoreSnapshotWith 恢复一个已加载的快照，带进度回调。
func RestoreSnapshotWith(repo Repository, snap *storage.Snapshot, dest string, cb func(done, total int64)) (int, int64, error) {
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return 0, 0, err
	}
	// 恢复到仓库目录里会把备份数据和仓库自身的文件混在一起。先按词法路径拦一次，
	// 免得在仓库里建出目录之后才报错。仅本地仓库有目录概念；远程仓库不适用。
	if local, ok := repo.(interface{ Root() string }); ok {
		repoRoot := realPath(local.Root())
		if pathWithin(repoRoot, destAbs) {
			return 0, 0, fmt.Errorf("restore: 恢复目标 %s 不能位于备份仓库 %s 之内", destAbs, local.Root())
		}
	}
	if err := os.MkdirAll(destAbs, 0o755); err != nil {
		return 0, 0, err
	}
	// dest 本身可以是符号链接（由使用者指定，视为可信）；dest 之内的链接一律拒绝。
	// 解析之后再按真实路径拦一次，覆盖经由符号链接绕进仓库的情况。
	destReal := realPath(destAbs)
	if local, ok := repo.(interface{ Root() string }); ok {
		if pathWithin(realPath(local.Root()), destReal) {
			return 0, 0, fmt.Errorf("restore: 恢复目标 %s 不能位于备份仓库 %s 之内", destReal, local.Root())
		}
	}

	rt := &restorer{repo: repo, dest: destReal}
	var files int
	var bytes int64
	for i := range snap.Files {
		fe := &snap.Files[i]
		target, err := rt.join(fe.Path)
		if err != nil {
			return files, bytes, err
		}
		if err := rt.ensureDir(filepath.Dir(target)); err != nil {
			return files, bytes, err
		}
		n, err := rt.writeFile(fe, target)
		if err != nil {
			return files, bytes, fmt.Errorf("restore: %s: %w", fe.Path, err)
		}
		files++
		bytes += n
		if cb != nil {
			cb(int64(files), int64(len(snap.Files)))
		}
	}
	return files, bytes, nil
}

// restorer 保存一次恢复任务的中间状态。
type restorer struct {
	repo Repository
	dest string          // 已解析符号链接的目标根目录
	dirs map[string]bool // 已确认是普通目录（非符号链接）的目录
}

// join 把快照中的相对路径安全地拼接在 dest 之下，返回目标路径。
func (rt *restorer) join(rel string) (string, error) {
	if !storage.ValidRelPath(rel) {
		return "", fmt.Errorf("restore: 快照包含不安全的路径 %q，已中止", rel)
	}
	parts := strings.Split(rel, "/")
	if runtime.GOOS == "windows" {
		for _, p := range parts {
			if !windowsSafeComponent(p) {
				return "", fmt.Errorf("restore: 路径 %q 含 Windows 不支持的文件名，无法恢复到 Windows，已中止", rel)
			}
		}
	}
	target := filepath.Join(append([]string{rt.dest}, parts...)...)
	// 双保险：各分量已逐个校验过，拼接结果理应仍在 dest 之内。
	if !pathWithin(rt.dest, target) {
		return "", fmt.Errorf("restore: 路径 %q 越过恢复目标目录，已中止", rel)
	}
	return target, nil
}

// ensureDir 确保目录 dir 存在、是普通目录，且从 dest 到它的每一级都不是符号链接。
//
// 恢复目标里如果事先埋着符号链接或目录联接（例如 sub → 别处），
// 不加检查地 MkdirAll 再写文件，数据就会落到 dest 之外。
func (rt *restorer) ensureDir(dir string) error {
	if rt.dirs == nil {
		rt.dirs = map[string]bool{}
	}
	if rt.dirs[dir] {
		return nil
	}
	if dir != rt.dest {
		if err := rt.ensureDir(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	info, err := os.Lstat(dir)
	switch {
	case os.IsNotExist(err):
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := checkPlainDir(dir, info); err != nil {
			return err
		}
	}
	rt.dirs[dir] = true
	return nil
}

// checkPlainDir 校验已存在的路径是普通目录而不是链接。
func checkPlainDir(dir string, info os.FileInfo) error {
	isLink := info.Mode()&os.ModeSymlink != 0
	if !isLink {
		// Windows 的目录联接（junction）不带 ModeSymlink 标记：
		// 跟随之后是另一个文件对象，据此识别。
		if followed, err := os.Stat(dir); err == nil && !os.SameFile(info, followed) {
			isLink = true
		}
	}
	if isLink || !info.IsDir() {
		return fmt.Errorf("restore: %s 已存在且不是普通目录（符号链接或非常规文件），为避免写到目标目录之外已中止", dir)
	}
	return nil
}

// writeFile 把一个文件写到 target：先写同目录临时文件，完整写完后再 rename。
// 返回写入的字节数。
func (rt *restorer) writeFile(fe *storage.FileEntry, target string) (int64, error) {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".sysos-backup-restore-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后为空操作

	var written int64
	for i := range fe.Chunks {
		data, err := rt.repo.GetChunk(fe.Chunks[i].Digest)
		if err != nil {
			tmp.Close()
			return 0, err
		}
		n, err := tmp.Write(data)
		written += int64(n)
		if err != nil {
			tmp.Close()
			return 0, err
		}
	}
	if runtime.GOOS != "windows" && fe.Mode != 0 {
		// 权限在 rename 之前设置，保证目标位置不会出现权限不对的文件。
		if err := tmp.Chmod(os.FileMode(fe.Mode & 0o7777)); err != nil {
			tmp.Close()
			return 0, err
		}
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return 0, err
	}
	// 修改时间必须在内容写完之后设置；尽力而为，失败不影响恢复结果。
	if !time.Unix(0, fe.ModTime).IsZero() {
		_ = os.Chtimes(target, time.Unix(0, fe.ModTime), time.Unix(0, fe.ModTime))
	}
	return written, nil
}
