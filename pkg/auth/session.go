package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// 会话/登录相关错误，供 HTTP 层映射为 401/403。
var (
	ErrInvalidToken    = errors.New("invalid token")
	ErrExpiredToken    = errors.New("token expired")
	ErrUnknownNonce    = errors.New("unknown or expired nonce")
	ErrBadSignature    = errors.New("invalid login signature")
	ErrAddressMismatch = errors.New("signature address mismatch")
)

// Session 负责「钱包签名登录 → 短期 token」的签发与校验。
// 采用无状态 HMAC token（不落库），nonce 存于内存（单实例有效，TTL 内一次性使用）。
type Session struct {
	ChainID int64
	secret  []byte
	ttl     time.Duration
	now     func() time.Time

	mu     sync.Mutex
	nonces map[string]nonceEntry
}

type nonceEntry struct {
	issuedAt time.Time
	expiry   time.Time
}

// NewSession 创建会话；secret 为空时使用进程级随机密钥（重启后旧 token 失效）。
func NewSession(secret []byte, ttl time.Duration, chainID int64) *Session {
	if len(secret) == 0 {
		secret = RandomSecret()
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	return &Session{
		ChainID: chainID,
		secret:  secret,
		ttl:     ttl,
		now:     time.Now,
		nonces:  make(map[string]nonceEntry),
	}
}

// RandomSecret 生成 32 字节随机密钥。
func RandomSecret() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

// IssueNonce 生成一次性随机 nonce（默认 5 分钟有效），返回 nonce 与签发时间。
func (s *Session) IssueNonce() (nonce string, issuedAt time.Time) {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	nonce = hex.EncodeToString(raw)
	now := s.now()
	s.mu.Lock()
	for k, v := range s.nonces {
		if now.After(v.expiry) {
			delete(s.nonces, k)
		}
	}
	s.nonces[nonce] = nonceEntry{issuedAt: now, expiry: now.Add(5 * time.Minute)}
	s.mu.Unlock()
	return nonce, now
}

// LoginMessage 构造待签名消息。前端必须使用完全一致的字符串（personal_sign）。
func LoginMessage(address string, chainID int64, nonce string, issuedAt time.Time) string {
	return fmt.Sprintf(
		"FELIX PerpDEX\nSign in to read your account.\n\nAddress: %s\nNonce: %s\nIssued At: %s\nChain ID: %d",
		address, nonce, issuedAt.UTC().Format(time.RFC3339), chainID,
	)
}

// Login 校验 personal_sign 签名并签发短期 token。
func (s *Session) Login(address, nonce, sigHex string) (token string, expiry time.Time, err error) {
	if !common.IsHexAddress(address) {
		return "", time.Time{}, fmt.Errorf("%w: bad address", ErrBadSignature)
	}
	addr := common.HexToAddress(address)

	s.mu.Lock()
	entry, ok := s.nonces[nonce]
	if ok {
		delete(s.nonces, nonce) // 一次性：无论成败都消费
	}
	s.mu.Unlock()
	if !ok {
		return "", time.Time{}, ErrUnknownNonce
	}
	if s.now().After(entry.expiry) {
		return "", time.Time{}, ErrUnknownNonce
	}

	msg := LoginMessage(addr.Hex(), s.ChainID, nonce, entry.issuedAt)
	recovered, verr := recoverPersonalSign(msg, sigHex)
	if verr != nil {
		return "", time.Time{}, verr
	}
	if recovered != addr {
		return "", time.Time{}, fmt.Errorf("%w: got %s want %s", ErrAddressMismatch, recovered.Hex(), addr.Hex())
	}

	expiry = s.now().Add(s.ttl)
	return s.sign(addr.Hex(), expiry), expiry, nil
}

// recoverPersonalSign 恢复 personal_sign（EIP-191）签名地址。
func recoverPersonalSign(msg, sigHex string) (common.Address, error) {
	raw := strings.TrimSpace(sigHex)
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "0x"), "0X")
	sig, err := hex.DecodeString(raw)
	if err != nil || len(sig) != 65 {
		return common.Address{}, fmt.Errorf("%w: bad signature length", ErrBadSignature)
	}
	if sig[64] >= 27 {
		sig[64] -= 27
	}
	pub, err := crypto.Ecrecover(accounts.TextHash([]byte(msg)), sig)
	if err != nil {
		return common.Address{}, fmt.Errorf("%w: ecrecover: %v", ErrBadSignature, err)
	}
	return common.BytesToAddress(crypto.Keccak256(pub[1:])[12:]), nil
}

func (s *Session) sign(sub string, exp time.Time) string {
	payload := struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}{Sub: sub, Exp: exp.Unix()}
	raw, _ := json.Marshal(payload)
	body := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return body + "." + sig
}

// Verify 校验 "Bearer <token>" 并返回地址。
func (s *Session) Verify(authHeader string) (common.Address, error) {
	h := strings.TrimSpace(authHeader)
	h = strings.TrimPrefix(h, "Bearer ")
	h = strings.TrimSpace(h)
	parts := strings.SplitN(h, ".", 2)
	if len(parts) != 2 {
		return common.Address{}, ErrInvalidToken
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(parts[0]))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(parts[1])) {
		return common.Address{}, ErrInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return common.Address{}, ErrInvalidToken
	}
	var payload struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return common.Address{}, ErrInvalidToken
	}
	if s.now().Unix() >= payload.Exp {
		return common.Address{}, ErrExpiredToken
	}
	if !common.IsHexAddress(payload.Sub) {
		return common.Address{}, ErrInvalidToken
	}
	return common.HexToAddress(payload.Sub), nil
}
