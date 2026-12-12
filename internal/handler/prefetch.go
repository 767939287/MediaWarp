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

// itemsQueryClient 预提取所需的最小查询能力
//
// Emby / Jellyfin 客户端均已实现，便于预提取服务在不同媒体服务器之间复用
type itemsQueryClient interface {
	QueryItems(params url.Values) ([]byte, error)
	QueryAdditionalParts(itemID string) ([]byte, error)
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
// 播放开始时先预读当前条目全部版本/分碟，再查询下一集并预读，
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

// OnPlaybackStart 播放开始时触发
//
// 1. 预读当前条目的全部版本/分碟（CD1、CD2 等）
// 2. 查找下一集（含跨季）并预读全部版本/分碟
// 3. 为下一集启动定时刷新
func (p *PrefetchService) OnPlaybackStart(itemID string, ua string) {
	if p == nil {
		return
	}

	generation := p.beginGeneration(itemID)

	// 当前条目全部版本/分碟先预读，覆盖 CD1→CD2、多版本切换等场景
	p.startPrefetch(itemID, ua, false)

	logging.Infof("[%s] 预提取：播放开始 %s，查询下一集...", p.label, itemID)

	runTimeTicks, seriesID, seasonID, seasonNumber, currentIndex, err := p.queryItemRuntime(itemID)
	if err != nil {
		logging.Debugf("[%s] 预提取：查询剧集信息失败: %v", p.label, err)
		return
	}
	if runTimeTicks <= 0 {
		logging.Debugf("[%s] 预提取：剧集 %s 运行时长为 0，不启动下一集预读", p.label, itemID)
		return
	}
	if seriesID == "" || currentIndex < 0 {
		logging.Debugf("[%s] 预提取：条目 %s 不是剧集（可能是电影），仅预读当前条目", p.label, itemID)
		return
	}

	runTimeSec := runTimeTicks / 10000000

	nextItemID, err := p.queryNextEpisodeID(seriesID, seasonID, seasonNumber, currentIndex)
	if err != nil {
		logging.Debugf("[%s] 预提取：查询下一集失败: %v", p.label, err)
		return
	}
	if nextItemID == "" {
		logging.Debugf("[%s] 预提取：剧集 %s 没有下一集（已在剧末），仅预读当前条目", p.label, itemID)
		return
	}

	p.startPrefetch(nextItemID, ua, true)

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
				p.startPrefetch(timer.nextID, timer.ua, true)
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
func (p *PrefetchService) startPrefetch(itemID string, ua string, force bool) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.doPrefetch(itemID, ua, force)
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

// doPrefetch 预读指定条目的全部版本/分碟
//
// force 为 true 时强制重新解析（定时刷新）；为 false 时优先使用缓存（当前条目）
func (p *PrefetchService) doPrefetch(itemID string, ua string, force bool) {
	p.sem <- struct{}{}
	defer func() { <-p.sem }()

	logging.Infof("[%s] 预提取：开始解析条目 %s 的直链（强制刷新: %v）", p.label, itemID, force)

	contents, err := p.getStrmContent(itemID)
	if err != nil {
		logging.Warningf("[%s] 预提取：获取条目 %s 的 Strm 内容失败: %v", p.label, itemID, err)
		return
	}
	if len(contents) == 0 {
		logging.Debugf("[%s] 预提取：条目 %s 不是 HTTPStrm，跳过", p.label, itemID)
		return
	}

	for _, content := range contents {
		if force {
			if _, err := p.strm.Refresh(content, ua); err != nil {
				// 刷新失败时保留原有缓存，等待下一次定时刷新重试
				logging.Warningf("[%s] 预提取：条目 %s 直链刷新失败，保留原有缓存: %v", p.label, itemID, err)
				continue
			}
			logging.Infof("[%s] 预提取：条目 %s 直链已缓存", p.label, itemID)
			continue
		}

		resolved := p.strm.Handle(content, ua)
		switch {
		case resolved == "":
			logging.Warningf("[%s] 预提取：条目 %s 直链解析失败", p.label, itemID)
		case resolved == content:
			logging.Debugf("[%s] 预提取：条目 %s 直链解析失败，已回退原始 URL，本次不缓存", p.label, itemID)
		default:
			logging.Infof("[%s] 预提取：条目 %s 直链已缓存", p.label, itemID)
		}
	}
}

// queryItemRuntime 查询条目运行时长与所属剧集/季/集信息
func (p *PrefetchService) queryItemRuntime(itemID string) (runTimeTicks int64, seriesID string, seasonID string, seasonNumber int64, indexNumber int64, err error) {
	params := url.Values{}
	params.Add("Ids", itemID)
	params.Add("Limit", "1")
	params.Add("Fields", "RunTimeTicks,SeriesId,SeasonId,ParentIndexNumber,IndexNumber")

	body, err := p.client.QueryItems(params)
	if err != nil {
		return 0, "", "", -1, -1, err
	}

	return gjson.GetBytes(body, "Items.0.RunTimeTicks").Int(),
		gjson.GetBytes(body, "Items.0.SeriesId").String(),
		gjson.GetBytes(body, "Items.0.SeasonId").String(),
		gjsonIntOr(body, "Items.0.ParentIndexNumber", -1),
		gjsonIntOr(body, "Items.0.IndexNumber", -1),
		nil
}

// queryNextEpisodeID 查询下一集
//
// 优先按 SeriesId 查全剧（可跨季）；季号缺失或全剧查询无结果时退回同季查询
func (p *PrefetchService) queryNextEpisodeID(seriesID string, seasonID string, seasonNumber int64, currentIndex int64) (string, error) {
	if seriesID != "" && seasonNumber >= 0 {
		params := url.Values{}
		params.Add("ParentId", seriesID)
		params.Add("Recursive", "true")
		params.Add("IncludeItemTypes", "Episode")
		params.Add("Fields", "ParentIndexNumber,IndexNumber")
		params.Add("SortBy", "ParentIndexNumber,IndexNumber")
		params.Add("SortOrder", "Ascending")
		params.Add("Limit", "1000")

		if body, err := p.client.QueryItems(params); err == nil {
			if items := gjson.GetBytes(body, "Items").Array(); len(items) > 0 {
				return pickNextEpisode(items, seasonNumber, currentIndex), nil
			}
			logging.Debugf("[%s] 预提取：全剧查询无结果，回退同季查询", p.label)
		} else {
			logging.Debugf("[%s] 预提取：全剧查询失败，回退同季查询: %v", p.label, err)
		}
	}

	params := url.Values{}
	params.Add("ParentId", seasonID)
	params.Add("IncludeItemTypes", "Episode")
	params.Add("Fields", "IndexNumber")
	params.Add("SortBy", "IndexNumber")
	params.Add("SortOrder", "Ascending")
	params.Add("Limit", "1000")

	body, err := p.client.QueryItems(params)
	if err != nil {
		return "", err
	}
	return pickNextInSeason(gjson.GetBytes(body, "Items").Array(), currentIndex), nil
}

// pickNextEpisode 从全剧剧集列表中挑选紧邻当前集的下一集（支持跨季）
func pickNextEpisode(items []gjson.Result, seasonNumber int64, currentIndex int64) string {
	var (
		nextID     string
		nextSeason int64
		nextIndex  int64
		found      bool
	)
	for _, item := range items {
		season := item.Get("ParentIndexNumber")
		index := item.Get("IndexNumber")
		if !season.Exists() || !index.Exists() {
			continue
		}
		itemSeason, itemIndex := season.Int(), index.Int()
		if itemSeason < seasonNumber || (itemSeason == seasonNumber && itemIndex <= currentIndex) {
			continue
		}
		if !found || itemSeason < nextSeason || (itemSeason == nextSeason && itemIndex < nextIndex) {
			found = true
			nextSeason, nextIndex = itemSeason, itemIndex
			nextID = item.Get("Id").String()
		}
	}
	return nextID
}

// pickNextInSeason 从同一季列表中挑选集号大于当前集的最小一集
func pickNextInSeason(items []gjson.Result, currentIndex int64) string {
	var (
		nextID    string
		nextIndex int64 = -1
	)
	for _, item := range items {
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
	return nextID
}

// getStrmContent 获取条目的所有 HTTPStrm 内容
//
// 包含主条目自身的 MediaSources，以及多碟/多个视频文件（Jellyfin 的 Multiple Parts、
// Emby 的 file stacking）通过 AdditionalParts 暴露的其余分碟
func (p *PrefetchService) getStrmContent(itemID string) ([]string, error) {
	contents, err := p.getItemStrmContents(itemID)
	if err != nil {
		return nil, err
	}
	contents = append(contents, p.getAdditionalPartContents(itemID)...)
	return dedupeStrings(contents), nil
}

// getItemStrmContents 获取单个条目 MediaSources 中的 HTTPStrm 内容
func (p *PrefetchService) getItemStrmContents(itemID string) ([]string, error) {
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
	contents := make([]string, 0, len(mediaSources))
	for _, mediaSource := range mediaSources {
		if content := mediaSource.Get("Path").String(); content != "" {
			contents = append(contents, content)
		}
	}
	return contents, nil
}

// getAdditionalPartContents 获取多碟条目的其余分碟的 HTTPStrm 内容
//
// 主条目只代表第一碟，其余分碟需通过 /Videos/{Id}/AdditionalParts 获取
func (p *PrefetchService) getAdditionalPartContents(itemID string) []string {
	body, err := p.client.QueryAdditionalParts(itemID)
	if err != nil {
		logging.Debugf("[%s] 预提取：条目 %s 查询分碟失败（可能没有分碟）: %v", p.label, itemID, err)
		return nil
	}

	var contents []string
	for _, part := range gjson.GetBytes(body, "Items").Array() {
		partPath := part.Get("Path").String()
		if !isStrmPath(partPath) {
			continue
		}
		if strmFileType, _ := recgonizeStrmFileType(partPath); strmFileType != constants.HTTPStrm {
			continue
		}
		for _, mediaSource := range part.Get("MediaSources").Array() {
			if content := mediaSource.Get("Path").String(); content != "" {
				contents = append(contents, content)
			}
		}
	}
	return contents
}

// gjsonIntOr 读取整数字段，缺失或非数字时返回默认值
func gjsonIntOr(body []byte, path string, fallback int64) int64 {
	result := gjson.GetBytes(body, path)
	if !result.Exists() || result.Type != gjson.Number {
		return fallback
	}
	return result.Int()
}

// dedupeStrings 去重并保持原有顺序
func dedupeStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

// isStrmPath 判断路径是否为 .strm 文件
func isStrmPath(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".strm")
}
