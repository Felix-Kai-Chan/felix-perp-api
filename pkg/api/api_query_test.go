package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func mustServer() *Server { return New(nil) }

func TestApiListOrdersInvalidUser(t *testing.T) {
	srv := mustServer()
	mux := http.NewServeMux()
	srv.RegisterMux(mux)
	req := httptest.NewRequest("GET", "/api/orders?user=not-an-address", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 got %d body=%s", w.Code, w.Body.String())
	}
}

func TestApiGetOrderMissingUser(t *testing.T) {
	srv := mustServer()
	mux := http.NewServeMux()
	srv.RegisterMux(mux)
	req := httptest.NewRequest("GET", "/api/orders/123", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 got %d", w.Code)
	}
}

func TestApiGetOrderInvalidUser(t *testing.T) {
	srv := mustServer()
	mux := http.NewServeMux()
	srv.RegisterMux(mux)
	req := httptest.NewRequest("GET", "/api/orders/123?user=not-an-address", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 got %d", w.Code)
	}
}

func TestApiListFillsInvalidUser(t *testing.T) {
	srv := mustServer()
	mux := http.NewServeMux()
	srv.RegisterMux(mux)
	req := httptest.NewRequest("GET", "/api/fills?user=nope", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 got %d", w.Code)
	}
}

func TestApiFillSettlementInvalidId(t *testing.T) {
	srv := mustServer()
	mux := http.NewServeMux()
	srv.RegisterMux(mux)
	req := httptest.NewRequest("GET", "/api/fills/notanumber/settlement", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 got %d", w.Code)
	}
}
