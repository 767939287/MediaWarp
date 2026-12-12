package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AkimioJR/MediaWarp/internal/config"
)

// 模拟 Items API 的客户端
type fakeItemsClient struct {
	mu       sync.Mutex
	requests []url.Values
	// blocking 非空时，第一次 Ids 查询会阻塞，直到该 channel 被关闭
	blocking     chan struct{}
	blockStarted chan struct{}
	blockOnce    sync.Once
}

func (f *fakeItemsClient) QueryItems(params url.Values) ([]byte, error) {
	f.mu.Lock()
	f.requests = append(f.requests, params)
	f.mu.Unlock()

	if f.blocking != nil && params.Get("Ids") != "" {
		f.blockOnce.Do(func() {
			if f.blockStarted != nil {
				close(f.blockStarted)
			}
			<-f.blocking
		})
	}

	body := map[string]any{"Items": []any{}}
	switch {
	case params.Get("Ids") == "100":
		body["Items"] = []any{map[string]any{
			"Id": "100", "RunTimeTicks": 600000000, "SeriesId": "s1", "SeasonId": "sea1", "IndexNumber": 1,
		}}
	case params.Get("Ids") == "102":
		body["Items"] = []any{map[string]any{
			"Id": "102", "Path": "/media/strm/http/102.strm",
			"MediaSources": []any{map[string]any{"Id": "102", "Path": "http://127.0.0.1:1/play/102"}},
		}}
	case params.Get("ParentId") == "sea1":
		body["Items"] = []any{
			map[string]any{"Id": "101", "IndexNumber": 1},
			map[string]any{"Id": "102", "IndexNumber": 2},
		}
	}
	return json.Marshal(body)
}

func setupPrefetchTestConfig() {
	config.HTTPStrm.Enable = true
	config.HTTPStrm.FinalURL = true
	config.HTTPStrm.PrefixList = []string{"/media/strm/http"}
	config.Cache.Enable = true
	config.Cache.HTTPStrmTTL = time.Minute
	config.Prefetch.Enable = true
	config.Prefetch.RefreshInterval = 0.25
	config.Prefetch.MaxConcurrentPrefetch = 2
	config.Prefetch.PrefetchCacheTTL = time.Minute
}

// Refresh 必须绕过缓存重新解析，否则定时刷新永远拿到旧直链
func TestHTTPStrmRefreshResolvesAgain(t *testing.T) {
	setupPrefetchTestConfig()

	var target atomic.Value
	target.Store("/final-a")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/play" {
			http.Redirect(w, r, target.Load().(string), http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	handler, err := newHTTPStrmHandler(true)
	if err != nil {
		t.Fatalf("创建 HTTPStrm 处理器失败：%v", err)
	}

	origin := srv.URL + "/play"
	if got := handler.Handle(origin, "test-ua"); got != srv.URL+"/final-a" {
		t.Fatalf("首次解析结果错误：%q", got)
	}

	// 直链变化后，普通 Handle 仍应命中缓存
	target.Store("/final-b")
	if got := handler.Handle(origin, "test-ua"); got != srv.URL+"/final-a" {
		t.Fatalf("普通请求应命中缓存，实际 %q", got)
	}

	// 定时刷新必须拿到新的直链，并覆盖缓存
	refreshed, err := handler.Refresh(origin, "test-ua")
	if err != nil {
		t.Fatalf("刷新直链失败：%v", err)
	}
	if refreshed != srv.URL+"/final-b" {
		t.Fatalf("刷新后应拿到新直链，实际 %q", refreshed)
	}
	if got := handler.Handle(origin, "test-ua"); got != srv.URL+"/final-b" {
		t.Fatalf("刷新后缓存未被覆盖，实际 %q", got)
	}
}

// 刷新失败时必须保留原有可用缓存
func TestHTTPStrmRefreshKeepsOldCacheOnFailure(t *testing.T) {
	setupPrefetchTestConfig()

	var broken atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/play" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	handler, err := newHTTPStrmHandler(true)
	if err != nil {
		t.Fatalf("创建 HTTPStrm 处理器失败：%v", err)
	}

	origin := srv.URL + "/play"
	want := srv.URL + "/final"
	if got := handler.Handle(origin, "test-ua"); got != want {
		t.Fatalf("首次解析结果错误：%q", got)
	}

	broken.Store(true)
	if _, err := handler.Refresh(origin, "test-ua"); err == nil {
		t.Fatal("上游异常时刷新应返回错误")
	}
	if got := handler.Handle(origin, "test-ua"); got != want {
		t.Fatalf("刷新失败后应保留旧缓存，实际 %q", got)
	}
}

// 播放停止后定时器必须被清理，重复播放开始不能留下多个定时器
func TestPrefetchServiceTimerLifecycle(t *testing.T) {
	setupPrefetchTestConfig()

	strm, err := newHTTPStrmHandler(true)
	if err != nil {
		t.Fatalf("创建 HTTPStrm 处理器失败：%v", err)
	}
	service := newPrefetchService(&fakeItemsClient{}, strm, "test")
	if service == nil {
		t.Fatal("预提取服务未创建")
	}

	service.OnPlaybackStart("100", "test-ua")
	if got := timerCount(service); got != 1 {
		t.Fatalf("播放开始后应创建 1 个定时器，实际 %d 个", got)
	}

	// 重复开始同一集：旧定时器应被替换而不是叠加
	service.OnPlaybackStart("100", "test-ua")
	if got := timerCount(service); got != 1 {
		t.Fatalf("重复播放开始后定时器数量应为 1，实际 %d 个", got)
	}

	service.OnPlaybackStop("100")
	if got := timerCount(service); got != 0 {
		t.Fatalf("播放停止后定时器应被清理，实际 %d 个", got)
	}
	service.StopAll()
	service.Wait()
}

// 启动流程还在查询时收到停止事件，不能残留定时器
func TestPrefetchServiceStopDuringStart(t *testing.T) {
	setupPrefetchTestConfig()

	block := make(chan struct{})
	started := make(chan struct{})
	client := &fakeItemsClient{blocking: block, blockStarted: started}

	strm, err := newHTTPStrmHandler(true)
	if err != nil {
		t.Fatalf("创建 HTTPStrm 处理器失败：%v", err)
	}
	service := newPrefetchService(client, strm, "test")
	if service == nil {
		t.Fatal("预提取服务未创建")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		service.OnPlaybackStart("100", "test-ua")
	}()
	<-started
	service.OnPlaybackStop("100") // 查询尚未返回时先停止
	close(block)
	<-done // 等待启动流程退出，避免其与后续用例并发访问配置

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if timerCount(service) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := timerCount(service); got != 0 {
		t.Fatalf("停止后不应创建定时器，实际仍有 %d 个", got)
	}
	service.Wait()
}

func timerCount(service *PrefetchService) int {
	service.mu.Lock()
	defer service.mu.Unlock()
	return len(service.timers)
}

func TestPrefetchInterval(t *testing.T) {
	if got := prefetchInterval(600, 0.25); got != 150*time.Second {
		t.Fatalf("600 秒视频按 25%% 刷新应为 150s，实际 %v", got)
	}
	if got := prefetchInterval(10, 0.25); got != 30*time.Second {
		t.Fatalf("间隔下限应为 30s，实际 %v", got)
	}
	if got := prefetchInterval(600, 0.25); got == 0 {
		t.Fatal("间隔不应为 0")
	}
}

// 固定响应的 Items 客户端，用于解析逻辑测试
type staticItemsClient struct {
	body string
	err  error
}

func (c staticItemsClient) QueryItems(url.Values) ([]byte, error) {
	return []byte(c.body), c.err
}

func TestQueryItemRuntimeMissingIndex(t *testing.T) {
	// 缺少 IndexNumber 时必须返回 -1，避免被当成第 1 集而预取错误的目标
	service := &PrefetchService{client: staticItemsClient{
		body: `{"Items":[{"Id":"x","RunTimeTicks":10000000,"SeriesId":"s","SeasonId":"sea"}]}`,
	}}

	runTimeTicks, seriesID, seasonID, indexNumber, err := service.queryItemRuntime("x")
	if err != nil {
		t.Fatalf("查询剧集信息失败：%v", err)
	}
	if runTimeTicks != 10000000 || seriesID != "s" || seasonID != "sea" {
		t.Fatalf("字段解析错误：%d %q %q", runTimeTicks, seriesID, seasonID)
	}
	if indexNumber != -1 {
		t.Fatalf("缺少 IndexNumber 时应为 -1，实际 %d", indexNumber)
	}
}

func TestQueryNextEpisodeIDSkipsMissingIndex(t *testing.T) {
	service := &PrefetchService{client: staticItemsClient{
		body: `{"Items":[{"Id":"a"},{"Id":"b","IndexNumber":3},{"Id":"c","IndexNumber":2}]}`,
	}}

	nextID, err := service.queryNextEpisodeID("sea1", 1)
	if err != nil {
		t.Fatalf("查询下一集失败：%v", err)
	}
	if nextID != "c" {
		t.Fatalf("应跳过缺少集号的条目并选择集号 2，实际 %q", nextID)
	}
}

func TestQueryNextEpisodeIDPicksSmallestGreater(t *testing.T) {
	setupPrefetchTestConfig()

	client := &fakeItemsClient{}
	service := &PrefetchService{client: client}

	nextID, err := service.queryNextEpisodeID("sea1", 0)
	if err != nil {
		t.Fatalf("查询下一集失败：%v", err)
	}
	if nextID != "101" {
		t.Fatalf("应选择大于当前集的最小集号 101，实际 %q", nextID)
	}
}

func TestNewPrefetchServiceRequiresFinalURL(t *testing.T) {
	setupPrefetchTestConfig()
	config.HTTPStrm.FinalURL = false

	strm, err := newHTTPStrmHandler(true)
	if err != nil {
		t.Fatalf("创建 HTTPStrm 处理器失败：%v", err)
	}
	if service := newPrefetchService(&fakeItemsClient{}, strm, "test"); service != nil {
		t.Fatal("未启用最终 URL 解析时不应创建预提取服务")
	}
}
