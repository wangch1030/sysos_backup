package image

import "sysos_backup/storage"

// Repository 是镜像备份/恢复依赖的存储接口。
// 本地 *storage.Repo 与 agent 的远程代理（internal/agentclient）都满足它，
// 因此整机镜像备份既能落本地仓库，也能由服务端派发到任意主机执行。
type Repository interface {
	// PutChunk 写入一个块，返回（指纹, 落盘字节, 是否新写入）。
	PutChunk(raw []byte) (string, int64, bool, error)
	// GetChunk 按指纹读取一个块（明文）。
	GetChunk(id string) ([]byte, error)
	// Sync 将已写数据持久化。
	Sync() error
	// SaveImage 登记镜像元数据。
	SaveImage(meta *storage.ImageMeta) error
	// LoadImage 按 ID 读取镜像元数据。
	LoadImage(id string) (*storage.ImageMeta, error)
}

var _ Repository = (*storage.Repo)(nil)
