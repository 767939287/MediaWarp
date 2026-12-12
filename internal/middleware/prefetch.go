package middleware

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/AkimioJR/MediaWarp/internal/handler"
	"github.com/AkimioJR/MediaWarp/internal/logging"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 预提取进度中间件
//
// 拦截 Emby/Jellyfin 的播放开始/停止上报，触发下一集直链预提取。
// 每台上游服务器有独立的处理器实例，因此这里通过传入的 handler 取对应实例。
func PrefetchProgress(mediaServerHandler handler.MediaServerHandler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if ctx.Request.Method != http.MethodPost {
			ctx.Next()
			return
		}

		prefetchService := mediaServerHandler.GetPrefetchService()
		if prefetchService == nil {
			ctx.Next()
			return
		}

		path := strings.ToLower(ctx.Request.URL.Path)

		// 播放开始：POST /Sessions/Playing
		isPlaybackStart := strings.HasSuffix(path, "/sessions/playing")
		// 播放停止：POST /Sessions/Playing/Stopped
		isPlaybackStop := strings.Contains(path, "/sessions/playing/stopped")
		if !isPlaybackStart && !isPlaybackStop {
			ctx.Next()
			return
		}

		itemID := ctx.Query("ItemId")
		if itemID == "" {
			bodyBytes, err := io.ReadAll(ctx.Request.Body)
			if err == nil && len(bodyBytes) > 0 {
				ctx.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
				if body := string(bodyBytes); strings.HasPrefix(strings.TrimSpace(body), "{") {
					itemID = gjson.Get(body, "ItemId").String()
				}
			}
		}
		if itemID == "" {
			logging.Debug("预提取：播放上报中未找到 ItemId，跳过")
			ctx.Next()
			return
		}

		if isPlaybackStart {
			logging.Infof("检测到播放开始: ItemId=%s", itemID)
			go prefetchService.OnPlaybackStart(itemID, ctx.Request.UserAgent())
		} else {
			logging.Infof("检测到播放停止: ItemId=%s", itemID)
			go prefetchService.OnPlaybackStop(itemID)
		}

		ctx.Next()
	}
}
