// Package wire 定义备份服务端与 agent 之间的通信协议。
//
// 帧格式（v1）：4 字节大端长度 + 负载。负载首字节为类型：
//
//	0 = 控制帧：JSON 请求/响应
//	1 = 块帧：[1:5] 指纹长度（u32 大端）+ 指纹 + 密文块数据
//
// 选择标准库 TLS + 自定义帧而不是 gRPC：agent 部署在大量客户机器上，
// 零外部依赖的静态单二进制是产品要求；mTLS、证书身份、块级幂等重传
// （断点续传）等核心属性不受影响，gRPC 可作为后续可选传输层。
package wire

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

// MaxFrameLen 限制单帧大小：块 ≤ 8MiB（storage.maxChunkSize），留足余量。
const MaxFrameLen = 32 << 20

// TagControl / TagChunk 是帧类型。
const (
	TagControl byte = 0
	TagChunk   byte = 1
)

// MaxDigestLen 是块指纹（64 位 hex）的长度上限。
const MaxDigestLen = 64

// Control 是控制帧的 JSON 负载。
type Control struct {
	// Op 是操作名：hello / begin / stat / put / commit / list / get /
	// image-save / image-load / ping / task / task-progress / task-result。
	Op string `json:"op"`

	// 请求字段
	Host       string          `json:"host,omitempty"`        // hello：agent 主机标识（须与证书 CN 一致）
	Tag        string          `json:"tag,omitempty"`         // begin：镜像/备份标签
	Source     string          `json:"source,omitempty"`      // begin：备份源路径
	Digests    []string        `json:"digests,omitempty"`     // stat：待查询的块指纹
	SnapshotID string          `json:"snapshot_id,omitempty"` // commit/get：快照 ID
	DocB64     string          `json:"doc_b64,omitempty"`     // commit/get：加密后的快照文档（base64）
	Files      int             `json:"files,omitempty"`       // commit：文件数
	RawSize    int64           `json:"raw_size,omitempty"`    // commit：逻辑数据量
	Mode       string          `json:"mode,omitempty"`        // commit：备份模式（full/incremental/differential）
	ImageID    string          `json:"image_id,omitempty"`    // image-load：镜像 ID
	Meta       json.RawMessage `json:"meta,omitempty"`        // image-save/image-load：镜像元数据（明文 JSON）

	// agent 模式
	Agent bool     `json:"agent,omitempty"` // hello：声明这是常驻 agent 连接
	Task  *TaskMsg `json:"task,omitempty"`  // 任务派发 / 进度 / 结果

	// 响应字段
	Session string       `json:"session,omitempty"` // hello/begin：会话标识
	OK      bool         `json:"ok,omitempty"`
	Error   string       `json:"error,omitempty"`
	Missing []string     `json:"missing,omitempty"` // stat：仓库缺失的指纹
	New     bool         `json:"new,omitempty"`     // put：是否新写入
	Written int64        `json:"written,omitempty"`
	CompLen int64        `json:"comp_len,omitempty"`
	Entries []IndexEntry `json:"entries,omitempty"` // list：恢复点索引
	Blob    []byte       `json:"-"`                 // 内部：get 的文档原文
}

// TaskMsg 是服务端派发到 agent 的任务消息，以及 agent 回传的进度/结果。
type TaskMsg struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`             // backup / restore / image-backup / image-restore
	Source      string          `json:"source,omitempty"` // 文件备份源
	Device      string          `json:"device,omitempty"` // 镜像备份设备 / 镜像恢复目标
	Tag         string          `json:"tag,omitempty"`
	Mode        string          `json:"mode,omitempty"` // backup：full / incremental / differential
	Dest        string          `json:"dest,omitempty"` // 恢复目标
	SnapshotID  string          `json:"snapshot_id,omitempty"`
	ImageID     string          `json:"image_id,omitempty"`
	ZeroFill    bool            `json:"zero_fill,omitempty"`
	RateLimitKB int             `json:"rate_limit_kb,omitempty"` // 传输限速（KB/s；0=用 agent 默认/不限）
	Frac        float64         `json:"frac,omitempty"`
	Detail      string          `json:"detail,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
}

// IndexEntry 是服务端索引条目（明文元数据：只有标识与统计，无路径/内容）。
type IndexEntry struct {
	ID      string `json:"id"`
	Time    int64  `json:"time"`
	Host    string `json:"host"`
	Source  string `json:"source"`
	Tag     string `json:"tag,omitempty"`
	Mode    string `json:"mode,omitempty"` // 备份模式（full/incremental/differential）
	Files   int    `json:"files"`
	RawSize int64  `json:"raw_size"`
	// Blob 是服务端内部字段（加密文档的 blob 指纹）；agent 侧忽略。
	Blob string `json:"blob,omitempty"`
}

// WriteControl 发送一个控制帧。
func WriteControl(w io.Writer, c *Control) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return writeFrame(w, TagControl, b)
}

// ReadFrame 读取一帧，返回类型与负载（负载不含 tag 字节）。
func ReadFrame(r io.Reader) (tag byte, payload []byte, err error) {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(l[:]) // 总长度，含 tag 字节
	if n < 2 || n > MaxFrameLen {
		return 0, nil, fmt.Errorf("wire: 帧长度非法 %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

// ParseControl 解析控制帧负载。
func ParseControl(payload []byte) (*Control, error) {
	var c Control
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, fmt.Errorf("wire: 控制帧解析失败: %w", err)
	}
	return &c, nil
}

// ParseChunk 解析块帧负载，返回指纹与数据。
func ParseChunk(payload []byte) (digest string, blob []byte, err error) {
	if len(payload) < 5 {
		return "", nil, fmt.Errorf("wire: 块帧过短")
	}
	dl := int(binary.BigEndian.Uint32(payload[1:5]))
	if dl <= 0 || dl > MaxDigestLen || 5+dl > len(payload) {
		return "", nil, fmt.Errorf("wire: 块帧指纹长度非法 %d", dl)
	}
	return string(payload[5 : 5+dl]), payload[5+dl:], nil
}

// ReadControl 接收一个控制帧。
func ReadControl(r io.Reader) (*Control, error) {
	tag, payload, err := ReadFrame(r)
	if err != nil {
		return nil, err
	}
	if tag != TagControl {
		return nil, fmt.Errorf("wire: 期望控制帧，收到类型 %d", tag)
	}
	return ParseControl(payload)
}

// WriteChunk 发送一个块帧：指纹 + 密文数据。
func WriteChunk(w io.Writer, digest string, blob []byte) error {
	payload := make([]byte, 5+len(digest)+len(blob))
	payload[0] = TagChunk
	binary.BigEndian.PutUint32(payload[1:5], uint32(len(digest)))
	copy(payload[5:], digest)
	copy(payload[5+len(digest):], blob)
	return writeFrame(w, TagChunk, payload)
}

// ReadChunk 接收一个块帧，返回指纹与数据。
func ReadChunk(r io.Reader) (digest string, blob []byte, err error) {
	tag, payload, err := ReadFrame(r)
	if err != nil {
		return "", nil, err
	}
	if tag != TagChunk {
		return "", nil, fmt.Errorf("wire: 期望块帧，收到类型 %d", tag)
	}
	return ParseChunk(payload)
}

func writeFrame(w io.Writer, tag byte, payload []byte) error {
	// 帧结构：[总长度(4，大端，含 tag 字节)][tag(1)][payload]
	buf := make([]byte, 0, 5+len(payload))
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(payload)+1))
	buf = append(buf, l[:]...)
	buf = append(buf, tag)
	buf = append(buf, payload...)
	_, err := w.Write(buf)
	return err
}
