package handler

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/AkimioJR/MediaWarp/constants"
	"github.com/AkimioJR/MediaWarp/internal/config"
)

// 媒体服务器处理接口
type MediaServerHandler interface {
	ReverseProxy(http.ResponseWriter, *http.Request) // 转发请求至上游服务器
	GetRegexpRouteRules() []RegexpRouteRule          // 获取正则路由表
	GetImageCacheRegexp() *regexp.Regexp             // 获取图片缓存正则表达式
	GetSubtitleCacheRegexp() *regexp.Regexp          // 字幕缓存正则表达式
	GetPrefetchService() *PrefetchService            // 下一集直链预提取服务（未启用时为 nil）
	GetType() constants.MediaServerType              // 获取媒体服务器类型
}

var ErrInvalidMediaServerType = errors.New("错误的媒体服务器类型")

// 创建媒体服务器处理器
//
// 每台上游媒体服务器对应一个独立的处理器实例，由配置中的 servers 列表决定
func New(setting config.MediaServerSetting) (MediaServerHandler, error) {
	switch setting.Type {
	case constants.EMBY:
		return NewEmbyServerHandler(setting.ADDR, setting.AUTH)
	case constants.JELLYFIN:
		return NewJellyfinHandler(setting.ADDR, setting.AUTH)
	case constants.FNTV:
		return NewFNTVHandler(setting.ADDR)
	default:
		return nil, fmt.Errorf("%w：%s", ErrInvalidMediaServerType, setting.Type)
	}
}
