package backup

import "sysos_backup/storage"

// Repository 是备份/恢复所需的最小存储能力。
//
// 本地实现为 *storage.Repo；远程实现（server/agent 拆分，见 internal/agentclient）
// 为 agent 侧客户端。backup 包只依赖本接口，对两者一视同仁——
// 远程模式下块在 agent 本地压缩加密后上传，服务端只见密文（E2E）。
type Repository interface {
	// StatChunk 查询块是否存在；存在时返回其落盘大小。
	StatChunk(digest string) (bool, int64, error)
	// PutChunk 写入一个原始块；返回指纹、落盘字节数、是否新写入。
	// 全零内容自动识别为零块指纹。
	PutChunk(raw []byte) (string, int64, bool, error)
	// GetChunk 读取并校验一个块。
	GetChunk(id string) ([]byte, error)
	// Sync 持久化已落盘的块（远程模式为空操作，服务端在 commit 时统一 Sync）。
	Sync() error
	// SaveSnapshot 原子保存快照元数据（同 ID 拒绝覆盖）。
	SaveSnapshot(s *storage.Snapshot) error
	// LoadSnapshot 按 ID 加载并校验快照。
	LoadSnapshot(id string) (*storage.Snapshot, error)
	// LatestSnapshotFor 返回指定主机与备份源的最新快照。
	LatestSnapshotFor(host, source string) (*storage.Snapshot, error)
	// LatestFullSnapshotFor 返回指定主机与备份源最近一次完全备份（full）的快照
	// （累计增量 differential 的基线）；没有时返回 (nil, nil)。
	LatestFullSnapshotFor(host, source string) (*storage.Snapshot, error)
}

// 编译期确认本地实现满足接口。
var _ Repository = (*storage.Repo)(nil)
