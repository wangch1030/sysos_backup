package storage

import "fmt"

// AgentCipher 是 server/agent 拆分后 agent 侧的加解密器。
//
// 密钥即仓库密钥（可用 bakup key-export 导出后分发到各 agent）。
// 压缩与加密都在 agent 本地完成：SealChunk 产出的 blob 是不透明密文，
// 可直接交给服务端存储；OpenChunk 在恢复时解密并校验。
// 服务端全程不见明文（E2E），与本包加密仓库的语义一致。
//
// 远程链路固定 AES-256-GCM：所有 agent 必须用同一算法产出同一密文，
// 服务端去重才成立；本地仓库 init -cipher 的选择不影响远程语义。
type AgentCipher struct {
	key []byte
	cc  *chunkCipher
}

// NewAgentCipher 用 32 字节仓库密钥构造 agent 加解密器。
func NewAgentCipher(key []byte) (*AgentCipher, error) {
	if len(key) != KeyLen {
		return nil, fmt.Errorf("storage: 密钥须为 %d 字节", KeyLen)
	}
	cc, err := newChunkCipher(key, SchemeAESGCM)
	if err != nil {
		return nil, err
	}
	return &AgentCipher{key: key, cc: cc}, nil
}

// SealChunk 压缩并加密一个原始块：返回块指纹（密文指纹）与可上传的 blob。
// 同一 (密钥, 内容) 的结果一致——服务端的去重语义与本包一致。
func (a *AgentCipher) SealChunk(raw []byte) (id string, blob []byte, err error) {
	return a.cc.sealChunk(raw)
}

// OpenChunk 解密并校验一个 blob（指纹不符或密文被篡改都会报错）。
func (a *AgentCipher) OpenChunk(id string, blob []byte) ([]byte, error) {
	return a.cc.openChunk(id, blob)
}

// SealDoc 加密一段文档（快照元数据等），随机 nonce。
func (a *AgentCipher) SealDoc(plain []byte) ([]byte, error) {
	return sealRandom(a.key, plain, SchemeAESGCM)
}

// OpenDoc 解密 SealDoc 的产物。
func (a *AgentCipher) OpenDoc(blob []byte) ([]byte, error) {
	return openRandom(a.key, blob, SchemeAESGCM)
}
