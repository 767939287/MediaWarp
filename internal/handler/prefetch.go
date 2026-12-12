package handler

import (
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/AkimioJR/MediaWarp/constants"
	"github.com/AkimioJR/MediaWarp/internal/config"
	"github.com/AkimioJR/MediaWarp/internal/logging"

	"github.com/tidwall/gjson"
)

// 定时刷新间隔上限，避免异常时长导致 ticker 间隔溢出
const maxPrefetchInterval = 24 * time.Hour

// itemsQueryClient 预提取所需的最小 Items 查询能力
//
// Emby / Jellyfin 客户端均已实现，便于预提取服务在不同媒体服务器之间复用
type itemsQueryClient interface {
	QueryItems(params url.Values) ([]byte, error)
}

// 播放定时器，用于定时刷新预提取缓存
type playbackTimer struct {
	ticker   *time.Ticker
	stopChan chan struct{}
	nextID   string // 下一集 ID
	ua       string // 播放客户端 UA，刷新时沿用
}

// 下一集直链预提取服务
//
// 播放开始时查询下一集，把其 HTTPStrm 直链预先解析并写入长 TTL 缓存，
// 并按视频时长定时强制刷新，保证播放到下一集时直链仍然有效
type PrefetchService struct {
	client itemsQueryClient
	strm   *HTTPStrmHandler
	label  string // 服务器标识，仅用于日志

	mu     sync.Mutex
	timers map[string]*playbackTimer
	gens   map[string]uint64 // 每个剧集的启动代际，用于丢弃过期的启动流程
	sem    chan struct{}     // 限制并发预提取数量
	wg     sync.WaitGroup    // 跟踪进行中的预提取任务，便于退出/测试等待
}

// 创建预提取服务
//
// 未启用预提取、或 HTTPStrm 最终 URL 解析不可用时返回 nil，调用方无需再判断配置
func newPrefetchService(client itemsQueryClient, strm *HTTPStrmHandler, label string) *PrefetchService {
	if !config.Prefetch.Enable {
		logging.Info("预提取服务未启用")
		return nil
	}
	if !config.HTTPStrm.Enable || !config.HTTPStrm.FinalURL {
		logging.Info("HTTPStrm 最终 URL 解析未启用，预提取服务不启用")
		return nil
	}

	maxConcurrent := config.Prefetch.MaxConcurrentPrefetch
	if maxConcurrent <= 0 {
		maxConcurrent = 3
	}

	service := &PrefetchService{
		client: client,
		strm:   strm,
		label:  label,
		timers: make(map[string]*playbackTimer),
		gens:   make(map[string]uint64),
		sem:    make(chan struct{}, maxConcurrent),
	}
	logging.Infof("[%s] 预提取服务已启用（间隔: %.0f%% 视频时长，最大并发: %d）",
		label, config.Prefetch.RefreshInterval*100, maxConcurrent)
	return service
}

// OnPlaybackStart 播放开始时触发：查询下一集并启动定时刷新
//
// 启动流程包含两次网络查询，其间可能收到播放停止或新的播放开始事件，
// 因此用代际号保证只有最新一次启动会真正创建定时器
func (p *PrefetchService) OnPlaybackStart(itemID string, ua string) {
	if p == nil {
		return
	}

	generation := p.beginGeneration(itemID)
	logging.Infof("[%s] 预提取：播放开始 %s，查询下一集...", p.label, itemID)

	runTimeTicks, seriesID, seasonID, currentIndex, err := p.queryItemRuntime(itemID)
	if err != nil {
		logging.Debugf("[%s] 预提取：查询剧集信息失败: %v", p.label, err)
		return
	}
	if runTimeTicks <= 0 {
		logging.Debugf("[%s] 预提取：剧集 %s 运行时长为 0，跳过", p.label, itemID)
		return
	}
	if seriesID == "" || seasonID == "" || currentIndex < 0 {
		logging.Debugf("[%s] 预提取：剧集 %s 缺少 SeriesId/SeasonId/IndexNumber（可能是电影），跳过", p.label, itemID)
		return
	}

	runTimeSec := runTimeTicks / 10000000

	nextItemID, err := p.queryNextEpisodeID(seasonID, currentIndex)
	if err != nil {
		logging.Debugf("[%s] 预提取：查询下一集失败: %v", p.label, err)
		return
	}
	if nextItemID == "" {
		logging.Debugf("[%s] 预提取：剧集 %s 没有下一集", p.label, itemID)
		return
	}

	p.startPrefetch(nextItemID, ua)

	interval := prefetchInterval(runTimeSec, config.Prefetch.RefreshInterval)
	timer := &playbackTimer{
		ticker:   time.NewTicker(interval),
		stopChan: make(chan struct{}),
		nextID:   nextItemID,
		ua:       ua,
	}

	p.mu.Lock()
	if p.gens[itemID] != generation { // 查询期间已收到停止或新的播放开始，丢弃本次结果
		p.mu.Unlock()
		timer.ticker.Stop()
		logging.Debugf("[%s] 预提取：剧集 %s 的启动流程已过期，跳过", p.label, itemID)
		return
	}
	if old, ok := p.timers[itemID]; ok { // 理论上已被 beginGeneration 停掉，这里防御一次
		close(old.stopChan)
	}
	p.timers[itemID] = timer
	p.mu.Unlock()

	logging.Infof("[%s] 预提取：当前剧集 %s（时长 %d 秒），下一集 %s，每 %v 刷新一次直链",
		p.label, itemID, runTimeSec, nextItemID, interval)

	go func() {
		for {
			select {
			case <-timer.ticker.C:
				logging.Infof("[%s] 预提取：定时刷新下一集 %s 的直链", p.label, timer.nextID)
				p.startPrefetch(timer.nextID, timer.ua)
			case <-timer.stopChan:
				logging.Infof("[%s] 预提取：停止定时器，剧集 %s 播放结束", p.label, itemID)
				timer.ticker.Stop()
				return
			}
		}
	}()
}

// OnPlaybackStop 播放停止时触发：停止定时刷新
func (p *PrefetchService) OnPlaybackStop(itemID string) {
	if p == nil {
		return
	}
	p.stopTimer(itemID)
}

// StopAll 停止所有定时器，用于进程退出
func (p *PrefetchService) StopAll() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for itemID, timer := range p.timers {
		close(timer.stopChan)
		delete(p.timers, itemID)
	}
}

// startPrefetch 异步执行一次预提取，并登记到 WaitGroup
func (p *PrefetchService) startPrefetch(itemID string, ua string) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.doPrefetch(itemID, ua)
	}()
}

// Wait 等待进行中的预提取任务结束（测试与退出阶段使用）
func (p *PrefetchService) Wait() {
	p.wg.Wait()
}

// beginGeneration 开始一次新的播放代际，并停掉该剧集上一代定时器
func (p *PrefetchService) beginGeneration(itemID string) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.gens[itemID]++
	if timer, ok := p.timers[itemID]; ok {
		close(timer.stopChan)
		delete(p.timers, itemID)
	}
	return p.gens[itemID]
}

func (p *PrefetchService) stopTimer(itemID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.gens[itemID]++ // 让正在查询中的启动流程失效
	if timer, ok := p.timers[itemID]; ok {
		close(timer.stopChan)
		delete(p.timers, itemID)
	}
}

// prefetchInterval 计算定时刷新间隔，限制在 [30s, 24h]
func prefetchInterval(runTimeSec int64, refreshInterval float64) time.Duration {
	seconds := float64(runTimeSec) * refreshInterval
	if seconds < 30 {
		seconds = 30
	}
	interval := time.Duration(seconds) * time.Second
	if interval <= 0 || interval > maxPrefetchInterval {
		return maxPrefetchInterval
	}
	return interval
}

// doPrefetch 强制重新解析下一集的直链并刷新缓存
func (p *PrefetchService) doPrefetch(itemID string, ua string) {
	p.sem <- struct{}{}
	defer func() { <-p.sem }()

	logging.Infof("[%s] 预提取：开始解析剧集 %s 的直链", p.label, itemID)

	contents, err := p.getStrmContent(itemID)
	if err != nil {
		logging.Warningf("[%s] 预提取：获取剧集 %s 的 Strm 内容失败: %v", p.label, itemID, err)
		return
	}
	if len(contents) == 0 {
		logging.Debugf("[%s] 预提取：剧集 %s 不是 HTTPStrm，跳过", p.label, itemID)
		return
	}

	for _, content := range contents {
		if _, err := p.strm.Refresh(content, ua); err != nil {
			// 刷新失败时保留原有缓存，等待下一次定时刷新重试
			logging.Warningf("[%s] 预提取：剧集 %s 直链刷新失败，保留原有缓存: %v", p.label, itemID, err)
			continue
		}
		logging.Infof("[%s] 预提取：剧集 %s 直链已缓存", p.label, itemID)
	}
}

// queryItemRuntime 查询剧集运行时长与所属季/集信息
func (p *PrefetchService) queryItemRuntime(itemID string) (runTimeTicks int64, seriesID string, seasonID string, indexNumber int64, err error) {
	params := url.Values{}
	params.Add("Ids", itemID)
	params.Add("Limit", "1")
	params.Add("Fields", "RunTimeTicks,SeriesId,SeasonId,IndexNumber")

	body, err := p.client.QueryItems(params)
	if err != nil {
		return 0, "", "", -1, err
	}

	indexResult := gjson.GetBytes(body, "Items.0.IndexNumber")
	if !indexResult.Exists() {
		indexNumber = -1 // 缺失时明确标记，避免被当成第 1 集
	} else {
		indexNumber = indexResult.Int()
	}

	return gjson.GetBytes(body, "Items.0.RunTimeTicks").Int(),
		gjson.GetBytes(body, "Items.0.SeriesId").String(),
		gjson.GetBytes(body, "Items.0.SeasonId").String(),
		indexNumber,
		nil
}

// queryNextEpisodeID 查询同一季中集号大于当前集的最小一集
func (p *PrefetchService) queryNextEpisodeID(seasonID string, currentIndex int64) (string, error) {
	params := url.Values{}
	params.Add("ParentId", seasonID)
	params.Add("IncludeItemTypes", "Episode")
	params.Add("Fields", "IndexNumber")
	params.Add("SortBy", "SortName")
	params.Add("SortOrder", "Ascending")
	params.Add("Limit", "100")

	body, err := p.client.QueryItems(params)
	if err != nil {
		return "", err
	}

	var (
		nextID    string
		nextIndex int64 = -1
	)
	for _, item := range gjson.GetBytes(body, "Items").Array() {
		index := item.Get("IndexNumber")
		if !index.Exists() {
			continue
		}
		value := index.Int()
		if value <= currentIndex {
			continue
		}
		if nextIndex < 0 || value < nextIndex {
			nextIndex = value
			nextID = item.Get("Id").String()
		}
	}
	return nextID, nil
}

// getStrmContent 获取指定剧集所有 MediaSource 的 HTTPStrm 内容
func (p *PrefetchService) getStrmContent(itemID string) ([]string, error) {
	params := url.Values{}
	params.Add("Ids", itemID)
	params.Add("Limit", "1")
	params.Add("Fields", "Path,MediaSources")

	body, err := p.client.QueryItems(params)
	if err != nil {
		return nil, err
	}

	itemPath := gjson.GetBytes(body, "Items.0.Path").String()
	if !isStrmPath(itemPath) {
		return nil, nil
	}
	if strmFileType, _ := recgonizeStrmFileType(itemPath); strmFileType != constants.HTTPStrm {
		return nil, nil
	}

	mediaSources := gjson.GetBytes(body, "Items.0.MediaSources").Array()
	if len(mediaSources) == 0 {
		return nil, nil
	}

	contents := make([]string, 0, len(mediaSources))
	for _, mediaSource := range mediaSources {
		if content := mediaSource.Get("Path").String(); content != "" {
			contents = append(contents, content)
		}
	}
	return contents, nil
}

// isStrmPath 判断路径是否为 .strm 文件
func isStrmPath(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".strm")
}
