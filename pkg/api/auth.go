package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/ethereum/go-ethereum/common"
)

// SetSession 注入登录会话。require=true 时，受保护的只读接口必须携带有效 token，
// 且请求的 user 必须等于 token 中的地址；require=false 时保持原有按地址读取（开发/演示）。
func (s *Server) SetSession(sess *auth.Session, require bool) {
	s.session = sess
	s.requireReadAuth = require
}

// GET /api/auth/status —— 告知前端是否需要对读接口登录。
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"required": s.session != nil && s.requireReadAuth,
	})
}

// POST /api/auth/nonce —— 签发一次性 nonce（含签发时间与 chainId）。
func (s *Server) handleAuthNonce(w http.ResponseWriter, r *http.Request) {
	if s.session == nil {
		http.Error(w, "auth not configured", http.StatusServiceUnavailable)
		return
	}
	nonce, issued := s.session.IssueNonce()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"nonce":     nonce,
		"issued_at": issued.UTC().Format(time.RFC3339),
		"chain_id":  s.session.ChainID,
	})
}

type loginRequest struct {
	Address   string `json:"address"`
	Nonce     string `json:"nonce"`
	Signature string `json:"signature"`
}

// POST /api/auth/login —— 校验钱包签名并签发短期 token。
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if s.session == nil {
		http.Error(w, "auth not configured", http.StatusServiceUnavailable)
		return
	}
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	token, expiry, err := s.session.Login(req.Address, req.Nonce, req.Signature)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"token":      token,
		"address":    common.HexToAddress(req.Address).Hex(),
		"expires_at": expiry.UTC().Format(time.RFC3339),
	})
}

// resolveUser 解析「本次读取的目标地址」：
//   - 鉴权关闭：回退到 ?user= 参数（保持原有行为）；
//   - 鉴权开启：校验 Bearer token，强制 user==登录地址（缺省则用 token 地址），否则 401/403。
func (s *Server) resolveUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := strings.TrimSpace(r.URL.Query().Get("user"))
	if s.session == nil || !s.requireReadAuth {
		return q, true
	}
	addr, err := s.session.Verify(r.Header.Get("Authorization"))
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return "", false
	}
	if q != "" && !strings.EqualFold(addr.Hex(), q) {
		http.Error(w, "user does not match authenticated address", http.StatusForbidden)
		return "", false
	}
	return addr.Hex(), true
}
