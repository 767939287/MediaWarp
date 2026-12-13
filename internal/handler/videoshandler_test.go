package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AkimioJR/MediaWarp/internal/config"
	"github.com/gin-gonic/gin"
)

// 客户端传来的 mediaSourceId 与接口返回的 MediaSource ID 格式不一致（横杠/大小写）时，
// 仍应匹配到 MediaSource 并 302 到直链，而不是回退上游导致 404
func TestEmbyVideosHandlerMatchesNormalizedMediaID(t *testing.T) {
	setupPrefetchTestConfig()
	config.Prefetch.Enable = false // 避免创建预提取服务

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/final" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/final", http.StatusFound)
	}))
	defer origin.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("Ids")
		var body map[string]any
		if id == "500" { // 路径中的条目 ID
			body = map[string]any{"Items": []any{map[string]any{
				"Id":   "500",
				"Path": "/media/strm/http/a.strm",
				"MediaSources": []any{map[string]any{
					"Id": "abcguid", "Path": origin.URL + "/play", "Protocol": "Http",
				}},
			}}}
		} else {
			body = map[string]any{"Items": []any{}}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer upstream.Close()

	h, err := NewEmbyServerHandler(upstream.URL, "test-key")
	if err != nil {
		t.Fatalf("创建 Emby 处理器失败：%v", err)
	}

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/Videos/500/stream?mediasourceid=abc-guid", nil)
	ctx.Request.Header.Set("User-Agent", "test-ua")

	h.VideosHandler(ctx)

	if recorder.Code != http.StatusFound {
		t.Fatalf("应 302 到直链，实际状态码 %d，响应：%s", recorder.Code, recorder.Body.String())
	}
	if location := recorder.Header().Get("Location"); location != origin.URL+"/final" {
		t.Fatalf("Location 错误：%q", location)
	}
}

// Jellyfin 对 .strm 远程 probe 失败时 Protocol 可能不是 Http，
// 但 MediaSource.Path 仍是可播放的 HTTP 链接，此时也应当 302 而不是回退上游
func TestEmbyVideosHandlerRedirectsHTTPPathWhenProtocolNotHTTP(t *testing.T) {
	setupPrefetchTestConfig()
	config.Prefetch.Enable = false

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/final" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/final", http.StatusFound)
	}))
	defer origin.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"Items": []any{map[string]any{
			"Id":   "600",
			"Path": "/media/strm/http/b.strm",
			"MediaSources": []any{map[string]any{
				"Id": "600", "Path": origin.URL + "/play", "Protocol": "File",
			}},
		}}}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer upstream.Close()

	h, err := NewEmbyServerHandler(upstream.URL, "test-key")
	if err != nil {
		t.Fatalf("创建 Emby 处理器失败：%v", err)
	}

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/Videos/600/stream?mediasourceid=600", nil)
	ctx.Request.Header.Set("User-Agent", "test-ua")

	h.VideosHandler(ctx)

	if recorder.Code != http.StatusFound {
		t.Fatalf("Protocol 非 Http 但 Path 是链接时也应 302，实际状态码 %d", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != origin.URL+"/final" {
		t.Fatalf("Location 错误：%q", location)
	}
}
