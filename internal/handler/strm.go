package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/AkimioJR/MediaWarp/internal/config"
	"github.com/AkimioJR/MediaWarp/internal/logging"
	"github.com/AkimioJR/MediaWarp/internal/service"
	"github.com/AkimioJR/MediaWarp/internal/service/alist"

	"github.com/allegro/bigcache/v3"
)

// HTTPStrmHandler HTTPStrm 直链处理器
//
// 每台上游媒体服务器对应一个独立实例：cache 为常规短 TTL 缓存，
// prefetchCache 为预提取专用长 TTL 缓存；实例之间互不共享，避免多台服务器同路径互相污染。
type HTTPStrmHandler struct {
	cache         *bigcache.BigCache // 常规缓存，TTL 由 cache.http_strm_ttl 控制
	prefetchCache *bigcache.BigCache // 预提取缓存，TTL 由 prefetch.prefetch_cache_ttl 控制
	client        *http.Client
}

// 创建 HTTPStrm 处理器
func newHTTPStrmHandler(enablePrefetchCache bool) (*HTTPStrmHandler, error) {
	handler := &HTTPStrmHandler{
		client: &http.Client{ // 创建自定义HTTP客户端配置
			Timeout: RedirectTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// 禁止自动重定向，以便手动处理
				return http.ErrUseLastResponse
			},
		},
	}

	if config.Cache.Enable && config.Cache.HTTPStrmTTL > 0 && config.HTTPStrm.FinalURL {
		cache, err := bigcache.New(context.Background(), bigcache.DefaultConfig(config.Cache.HTTPStrmTTL))
		if err != nil {
			return nil, fmt.Errorf("创建 HTTPStrm 缓存失败: %w", err)
		}
		handler.cache = cache
		logging.Info("启用 HTTPStrm 缓存，TTL: ", config.Cache.HTTPStrmTTL)
	}

	// 预提取专用缓存：TTL 与 http_strm_ttl 解耦，播放中定时刷新会持续回填续期。
	// 预提取直链条目很少，使用精简配置，避免 bigcache 默认配置预分配大量内存。
	// 飞牛影视等不支持预提取的服务器不创建长 TTL 缓存，避免旧直链被长时间缓存
	if enablePrefetchCache && config.Prefetch.Enable && config.Prefetch.PrefetchCacheTTL > 0 {
		prefetchCache, err := bigcache.New(context.Background(), bigcache.Config{
			Shards:             64,
			LifeWindow:         config.Prefetch.PrefetchCacheTTL,
			CleanWindow:        5 * time.Minute,
			MaxEntriesInWindow: 100,
			MaxEntrySize:       2048,
			HardMaxCacheSize:   16, // 16MB 硬上限
			Verbose:            false,
		})
		if err != nil {
			return nil, fmt.Errorf("创建预提取缓存失败: %w", err)
		}
		handler.prefetchCache = prefetchCache
		logging.Info("启用预提取长 TTL 缓存，TTL: ", config.Prefetch.PrefetchCacheTTL)
	}

	return handler, nil
}

// Handle 解析 content 的最终直链并返回
//
// 优先读缓存；解析失败时回退返回原始 URL，且绝不把失败结果写入缓存
func (handler *HTTPStrmHandler) Handle(content string, ua string) string {
	if !config.HTTPStrm.FinalURL {
		logging.Debug("HTTPStrm 未启用获取最终 URL，直接使用原始 URL: ", content)
		return content
	}

	key := strmCacheKey(content, ua)
	if handler.cache != nil {
		if cachedURL, ok := takeValidCachedURL(handler.cache, "HTTPStrm", key); ok {
			// 命中缓存后重新写入，重置 TTL 以延长存活期到下一次提取，
			// 保证预提取的直链不会在播放中途因 TTL 到期而失效
			if err := handler.cache.Set(key, []byte(cachedURL)); err != nil {
				logging.Warning("续期 HTTPStrm 缓存失败: ", err)
			}
			logging.Infof("HTTPStrm 重定向至: %s (缓存)", cachedURL)
			return cachedURL
		}
	}

	// 二级兜底：查预提取长 TTL 缓存，命中则回填常规缓存并返回
	if handler.prefetchCache != nil {
		if cachedURL, ok := takeValidCachedURL(handler.prefetchCache, "预提取", key); ok {
			if handler.cache != nil {
				if err := handler.cache.Set(key, []byte(cachedURL)); err != nil {
					logging.Warning("回填 HTTPStrm 缓存失败: ", err)
				}
			}
			logging.Infof("HTTPStrm 重定向至: %s (预取缓存)", cachedURL)
			return cachedURL
		}
	}

	finalURL, err := handler.resolveAndCache(content, ua)
	if err != nil {
		// 解析失败时回退使用原始 URL，且绝不写缓存：
		// 失败结果一旦入库会被反复命中并不断续期，导致该路径后续播放全部失败，只能重启进程恢复
		logging.Warningf("获取最终 URL 失败，回退使用原始 URL(%s): %v", content, err)
		return content
	}
	logging.Info("HTTPStrm 重定向至: ", finalURL)
	return finalURL
}

// Refresh 强制重新解析直链并覆盖缓存
//
// 供预提取的定时刷新使用：跳过两级缓存读取，保证直链真正被刷新；
// 解析失败时保留原有缓存，避免把本来可用的旧直链删掉
func (handler *HTTPStrmHandler) Refresh(content string, ua string) (string, error) {
	if !config.HTTPStrm.FinalURL {
		return content, fmt.Errorf("未启用 HTTPStrm 最终 URL 解析")
	}
	finalURL, err := handler.resolveAndCache(content, ua)
	if err != nil {
		return "", err
	}
	logging.Info("HTTPStrm 刷新直链至: ", finalURL)
	return finalURL, nil
}

// resolveAndCache 解析最终 URL 并写入缓存
func (handler *HTTPStrmHandler) resolveAndCache(content string, ua string) (string, error) {
	logging.Debug("HTTPStrm 启用获取最终 URL，开始尝试获取最终 URL")
	finalURL, err := getFinalURL(handler.client, content, ua)
	if err != nil {
		return "", err
	}
	if finalURL == "" {
		return "", fmt.Errorf("解析结果为空")
	}

	key := strmCacheKey(content, ua)
	if handler.cache != nil {
		if err := handler.cache.Set(key, []byte(finalURL)); err != nil {
			logging.Warning("缓存 HTTPStrm URL 失败: ", err)
		}
	}
	if handler.prefetchCache != nil {
		if err := handler.prefetchCache.Set(key, []byte(finalURL)); err != nil {
			logging.Warning("缓存预提取直链失败: ", err)
		}
	}
	return finalURL, nil
}

// strmCacheKey 生成 HTTPStrm 缓存 key
//
// 必须带上 UA：部分 CDN（如 115）会把直链与解析时的 User-Agent 绑定，
// 若不同客户端共用同一个缓存值，会拿到给别的 UA 签名的地址而播放失败
func strmCacheKey(content string, ua string) string {
	return content + "\x00" + ua
}

// takeValidCachedURL 读取缓存中的有效直链
//
// 空值视为历史版本解析失败时遗留的污染条目：删除并当作未命中，
// 避免命中后 302 到空地址、且因续期而永不过期
func takeValidCachedURL(cache *bigcache.BigCache, cacheName string, content string) (string, bool) {
	cachedURL, err := cache.Get(content)
	if err != nil {
		return "", false
	}
	if len(cachedURL) == 0 {
		if err := cache.Delete(content); err != nil {
			logging.Warningf("清理无效%s缓存失败: %v", cacheName, err)
		}
		return "", false
	}
	return string(cachedURL), true
}

type resolutionInfo struct {
	width  uint
	height uint
	name   string
}
type TranscodeResourceInfo struct {
	url        string
	isM3U8     bool
	expireAt   time.Time
	resolution resolutionInfo
}

type alistStrmResult struct {
	url                string                  // 重定向 URL
	fileSize           int64                   // 文件大小（字节）
	transcodeResources []TranscodeResourceInfo // 转码资源列表
}

func alistStrmHandler(content string, alistAddr string, needTranscodeResourceInfo bool) (*alistStrmResult, error) {
	startTime := time.Now()
	defer func() {
		logging.Debugf("获取 AlistStrm 重定向 URL 耗时：%s", time.Since(startTime))
	}()

	client, err := service.GetAlistClient(alistAddr)
	if err != nil {
		return nil, fmt.Errorf("获取 AlistClient 失败：%w", err)
	}

	fileData, err := client.FsGet(&alist.FsGetRequest{Path: content, Page: 1})
	if err != nil {
		return nil, fmt.Errorf("获取文件信息失败：%w", err)
	}

	res := alistStrmResult{
		transcodeResources: make([]TranscodeResourceInfo, 0),
	}

	if config.AlistStrm.RawURL {
		res.url = fileData.RawURL
	} else {
		res.url = client.BuildFileDownloadURL(content, fileData.Sign)
	}
	logging.Infof("AlistStrm 重定向至：%s", res.url)

	res.fileSize = fileData.Size

	if needTranscodeResourceInfo {
		previewData, err := client.GetVideoPreviewData(content, "")
		if err != nil {
			logging.Warningf("%#v 获取视频预览信息失败：%+v", fileData, err)
			return &res, nil // 即使获取预览信息失败，也返回基本的重定向 URL 和文件大小
		}
		for _, task := range previewData.VideoPreviewPlayInfo.LiveTranscodingTaskList {
			if task.Url != "" {
				u, err := url.Parse(task.Url)
				if err != nil {
					logging.Warningf("解析转码资源 URL 失败: %s, URL: %s", err, task.Url)
					continue
				}
				expireStr := u.Query().Get("x-oss-expires")
				if expireStr == "" {
					logging.Warningf("转码资源 URL 中未找到 x-oss-expires 参数，URL: %s", task.Url)
					continue
				}
				tsInt, err := strconv.ParseInt(expireStr, 10, 64)
				if err != nil {
					logging.Warningf("解析转码资源 URL 中的 x-oss-expires 参数失败: %+v, URL: %s", err, task.Url)
					continue
				}
				info := TranscodeResourceInfo{
					url:      task.Url,
					isM3U8:   strings.HasSuffix(u.Path, ".m3u8"),
					expireAt: time.Unix(tsInt, 0),
					resolution: resolutionInfo{
						width:  uint(task.TemplateHeight),
						height: uint(task.TemplateHeight),
						name:   task.TemplateName,
					},
				}
				res.transcodeResources = append(res.transcodeResources, info)
			}
		}
	}

	return &res, nil
}
