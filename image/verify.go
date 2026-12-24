package image

import (
	"fmt"

	"sysos_backup/storage"
)

// VerifyResult 是镜像完整性校验报告。
type VerifyResult struct {
	ImageID  string   `json:"image_id"`
	Refs     int      `json:"refs"`               // 去重后的块引用数
	Verified int      `json:"verified"`           // 读取并校验通过的块数
	Problems []string `json:"problems,omitempty"` // "指纹: 原因"（缺失或校验失败）
}

// OK 报告镜像是否完好。
func (r *VerifyResult) OK() bool { return len(r.Problems) == 0 }

// Verify 逐块校验一个镜像的全部块引用：读取每个块并重算 SHA-256
// （远程模式下即拉取解密，密文被篡改同样会在这里暴露）。
// progress 可为 nil；total 为去重后的块数。
func Verify(repo Repository, id string, progress func(done, total int)) (*VerifyResult, error) {
	meta, err := repo.LoadImage(id)
	if err != nil {
		return nil, err
	}
	res := verifyMeta(repo, meta, progress)
	return res, nil
}

// VerifyAll 校验本地仓库中全部镜像（新→旧）。
// 远程镜像的校验发生在恢复读取时（GetChunk 逐块验证/解密），
// 服务端索引里的元数据不含块内容，无需单独巡检。
func VerifyAll(repo *storage.Repo, progress func(done, total int)) ([]*VerifyResult, error) {
	list, err := repo.ListImages()
	if err != nil {
		return nil, err
	}
	out := make([]*VerifyResult, 0, len(list))
	for i := range list {
		meta := list[i]
		res := verifyMeta(repo, &meta, func(d, t int) {
			if progress != nil {
				progress(d, t)
			}
		})
		out = append(out, res)
	}
	return out, nil
}

// verifyMeta 校验一份已加载的镜像元数据。
func verifyMeta(repo Repository, meta *storage.ImageMeta, progress func(done, total int)) *VerifyResult {
	res := &VerifyResult{ImageID: meta.ID}
	// 同一块可能被多个 Extent 引用；按指纹去重后逐块校验。
	seen := make(map[string]bool)
	var digests []string
	for _, e := range meta.Extents {
		for _, c := range e.Chunks {
			if !seen[c.Digest] {
				seen[c.Digest] = true
				digests = append(digests, c.Digest)
			}
		}
	}
	res.Refs = len(digests)
	for i, d := range digests {
		if _, err := repo.GetChunk(d); err != nil {
			res.Problems = append(res.Problems, fmt.Sprintf("%s: %v", d, err))
		} else {
			res.Verified++
		}
		if progress != nil {
			progress(i+1, len(digests))
		}
	}
	return res
}
