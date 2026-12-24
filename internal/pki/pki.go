// Package pki 生成与管理备份服务端的 PKI：CA、服务端证书、每机 agent 证书。
//
// v1 采用简单的"一 CA + 每机一张客户端证书"模型：
// agent 的证书 CN = 主机标识，服务端据此鉴权与审计；
// 证书有效期 10 年（离线签发，轮换机制后续）。
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"time"
)

// Validity 证书有效期。
const Validity = 10 * 365 * 24 * time.Hour

// KeyPair 是一对 PEM 编码的证书与私钥。
type KeyPair struct {
	CertPEM []byte
	KeyPEM  []byte
}

// CA 是自建 CA 的证书与私钥。Key 为私钥本体（pki 内部与调用方加载私钥后复用）。
type CA struct {
	Cert   *x509.Certificate
	CertPE []byte
	KeyPEM []byte
	Key    *ecdsa.PrivateKey
}

// NewCA 生成自签名 CA（ECDSA P-256）。
func NewCA() (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "sysos_backup CA", Organization: []string{"sysos_backup"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(Validity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	keyPEM, err := marshalKey(key)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, CertPE: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), KeyPEM: keyPEM, Key: key}, nil
}

// IssueHost 为主机签发客户端证书：CN = hostID，用途为客户端认证。
func (ca *CA) IssueHost(hostID string) (*KeyPair, error) {
	if hostID == "" {
		return nil, fmt.Errorf("pki: 主机标识为空")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: hostID, Organization: []string{"sysos_backup"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(Validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	return sign(ca, tmpl, &key.PublicKey, key)
}

// IssueServer 为服务端签发证书：SAN 含所有 DNS 名与 IP。
func (ca *CA) IssueServer(dnsNames []string, ips []net.IP) (*KeyPair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: "sysos_backup server", Organization: []string{"sysos_backup"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(Validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	return sign(ca, tmpl, &key.PublicKey, key)
}

func sign(ca *CA, tmpl *x509.Certificate, pub interface{}, key *ecdsa.PrivateKey) (*KeyPair, error) {
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, pub, ca.Key)
	if err != nil {
		return nil, err
	}
	keyPEM, err := marshalKey(key)
	if err != nil {
		return nil, err
	}
	return &KeyPair{
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:  keyPEM,
	}, nil
}

func marshalKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

func serial() *big.Int {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return big.NewInt(1)
	}
	b[0] &= 0x7F // 正数
	return new(big.Int).SetBytes(b)
}
