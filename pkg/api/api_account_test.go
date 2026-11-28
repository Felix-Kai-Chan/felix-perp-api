package api

import (
	"net/http"
	"testing"
)

// 账户/流水接口在无 margin manager（未接 PG）时应各自按护栏返回：非法地址 400、未配置 503。
func TestAccountAndLedgerGuards(t *testing.T) {
	s := New(nil) // mgr == nil

	cases := []struct {
		name   string
		target string
		want   int
	}{
		{"account bad user", "/api/account?user=not-an-address", http.StatusBadRequest},
		{"account no mgr", "/api/account?user=0x1111111111111111111111111111111111111111", http.StatusServiceUnavailable},
		{"ledger bad user", "/api/ledger?user=xyz", http.StatusBadRequest},
		{"ledger no mgr", "/api/ledger?user=0x1111111111111111111111111111111111111111", http.StatusServiceUnavailable},
		{"deposits bad user", "/api/deposits?user=xyz", http.StatusBadRequest},
		{"deposits no lister", "/api/deposits?user=0x1111111111111111111111111111111111111111", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(s, http.MethodGet, tc.target)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
