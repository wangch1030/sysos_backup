package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// 镜像恢复点的存取，与快照同构：images/ 目录、原子落盘、整体加密、只增不改。

func (r *Repo) imageDir() string {
	return filepath.Join(r.root, "images")
}

func (r *Repo) imageExt() string {
	if r.Encrypted() {
		return ".enc"
	}
	return ".json"
}

func (r *Repo) imagePath(id string) string {
	return r.imageDir() + string(os.PathSeparator) + id + r.imageExt()
}

// SaveImage 校验并原子保存镜像元数据。同 ID 已存在时拒绝覆盖。
func (r *Repo) SaveImage(m *ImageMeta) error {
	if err := m.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if r.Encrypted() {
		if b, err = sealDoc(r.key, b, r.cipherScheme()); err != nil {
			return err
		}
	}
	dir := r.imageDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(r.imagePath(m.ID)); err == nil {
		return fmt.Errorf("storage: 镜像 %s: %w", m.ID, ErrSnapshotExists)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := writeFileAtomic(dir, m.ID+r.imageExt(), b); err != nil {
		return err
	}
	return syncDir(dir)
}

// imageIDs 返回全部镜像 ID，按文件名倒序。
func (r *Repo) imageIDs() ([]string, error) {
	entries, err := os.ReadDir(r.imageDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".tmp-") {
			continue
		}
		for _, ext := range []string{".json", ".enc"} {
			if strings.HasSuffix(name, ext) {
				ids = append(ids, strings.TrimSuffix(name, ext))
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return ids, nil
}

// ListImages 返回全部镜像恢复点摘要（按时间倒序）。
func (r *Repo) ListImages() ([]ImageMeta, error) {
	ids, err := r.imageIDs()
	if err != nil {
		return nil, err
	}
	var out []ImageMeta
	for _, id := range ids {
		m, err := r.LoadImage(id)
		if err != nil {
			continue
		}
		out = append(out, *m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Time != out[j].Time {
			return out[i].Time > out[j].Time
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// LoadImage 按 ID 加载镜像元数据并校验。
func (r *Repo) LoadImage(id string) (*ImageMeta, error) {
	if !ValidSnapshotID(id) {
		return nil, fmt.Errorf("storage: 非法镜像 ID %.64q", id)
	}
	b, err := os.ReadFile(r.imagePath(id))
	if err != nil {
		return nil, fmt.Errorf("storage: 镜像不存在 %s: %w", id, err)
	}
	if r.Encrypted() {
		if b, err = openDoc(r.key, b, r.cipherScheme()); err != nil {
			return nil, fmt.Errorf("storage: 镜像解密失败 %s: %w", id, err)
		}
	}
	var m ImageMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("storage: 镜像解析失败 %s: %w", id, err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}
