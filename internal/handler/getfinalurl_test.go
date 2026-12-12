package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AkimioJR/MediaWarp/internal/config"
)

// 上游拒绝 HEAD（405）但允许 GET 时，应改用 GET 重试并返回可播放地址，
// 避免 MX Player 等外部播放器拿不到直链
func TestGetFinalURLRetriesWithGetWhenHeadRejected(t *testing.T) {
	config.HTTPStrm.CompatibilityMode = false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	got, err := getFinalURL(srv.Client(), srv.URL+"/play", "test-ua")
	if err != nil {
		t.Fatalf("HEAD 被拒时应回退 GET 成功，实际报错：%v", err)
	}
	if got != srv.URL+"/play" {
		t.Fatalf("返回地址错误：%q", got)
	}
}

// HEAD 和 GET 都异常时仍应判定为解析失败，避免把失效地址写进缓存
func TestGetFinalURLFailsWhenBothMethodsRejected(t *testing.T) {
	config.HTTPStrm.CompatibilityMode = false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	if _, err := getFinalURL(srv.Client(), srv.URL+"/play", "test-ua"); err == nil {
		t.Fatal("HEAD 与 GET 都返回 403 时应返回错误")
	}
}
