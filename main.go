package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/AkimioJR/MediaWarp/constants"
	"github.com/AkimioJR/MediaWarp/internal/config"
	"github.com/AkimioJR/MediaWarp/internal/handler"
	"github.com/AkimioJR/MediaWarp/internal/logging"
	"github.com/AkimioJR/MediaWarp/internal/router"
	"github.com/AkimioJR/MediaWarp/internal/service"
	"github.com/AkimioJR/MediaWarp/utils"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
)

var (
	isDebug     bool   // 开启调试模式
	showVersion bool   // 显示版本信息
	configPath  string // 配置文件路径
)

// 输出致命错误并返回进程退出码
//
// 日志被配置为不输出到终端时，额外把启动错误写入标准错误，避免"启动失败但没有任何输出"
func fatal(err error) int {
	logging.Error(err)
	if !config.Logger.ServiceLogger.Console {
		fmt.Fprintf(os.Stderr, "%v\n", err)
	}
	return 1
}

// 单个监听实例
type listeningServer struct {
	name string       // 上游媒体服务器名称
	srv  *http.Server // HTTP 服务
	ln   net.Listener // 已绑定的监听器
	// 媒体服务器处理器，退出时用于停止预提取定时器
	mediaServerHandler handler.MediaServerHandler
}

func init() {
	gin.SetMode(gin.ReleaseMode)

	flag.BoolVar(&showVersion, "version", false, "显示版本信息")
	flag.BoolVar(&isDebug, "debug", false, "是否启用调试模式")
	flag.StringVar(&configPath, "config", "config/config.yaml", "指定配置文件路径")
	flag.Parse()

	fmt.Println(constants.LOGO)
	fmt.Println(utils.Center(fmt.Sprintf(" MediaWarp %s ", config.Version().AppVersion), 71, "="))
}

func main() {
	os.Exit(run())
}

// 启动并运行 MediaWarp
//
// 返回值作为进程退出码：0 表示正常退出，1 表示启动或运行出错
func run() int {
	if showVersion {
		versionInfo, _ := json.MarshalIndent(config.Version(), "", "  ")
		fmt.Println(string(versionInfo))
		return 0
	}

	if isDebug {
		logging.SetLevel(logrus.DebugLevel)
		logging.Info("已启用调试模式")
	}

	defer func() {
		logging.Info("MediaWarp 已退出")
	}()

	logging.Info("正在加载配置文件: ", configPath)

	if err := config.Init(configPath); err != nil { // 初始化配置
		return fatal(fmt.Errorf("配置初始化失败: %w", err))
	}

	logging.Init()            // 初始化日志
	service.InitAlistClient() // 初始化Alist服务器

	listeningServers := make([]*listeningServer, 0, len(config.Servers))
	for _, setting := range config.Servers {
		if setting.Type != constants.FNTV && setting.AUTH == "" {
			logging.Warningf("上游媒体服务器 [%s] 未配置认证方式（auth），转码/直链等依赖 API 的功能可能无法生效", setting.Name)
		}
		mediaServerHandler, err := handler.New(setting) // 初始化媒体服务器处理器
		if err != nil {
			return fatal(fmt.Errorf("媒体服务器处理器初始化失败 [%s]: %w", setting.Name, err))
		}
		logging.Infof("上游媒体服务器 [%s] 类型：%s，服务器地址：%s，监听端口：%d", setting.Name, setting.Type, setting.ADDR, setting.Port)
		listeningServers = append(listeningServers, &listeningServer{
			name:               setting.Name,
			mediaServerHandler: mediaServerHandler,
			srv: &http.Server{
				Handler:           router.InitRouter(mediaServerHandler), // 路由初始化
				ReadHeaderTimeout: 10 * time.Second,                      // 防止慢速请求头长期占用连接
			},
		})
	}

	// 同步绑定所有端口，任一端口绑定失败时立即失败，避免出现"日志显示启动成功但实际未监听"的情况
	for index, setting := range config.Servers {
		ln, err := net.Listen("tcp", config.ListenAddr(setting.Port))
		if err != nil {
			for _, bound := range listeningServers[:index] {
				bound.ln.Close()
			}
			return fatal(fmt.Errorf("监听端口 %d 失败 [%s]：%w", setting.Port, setting.Name, err))
		}
		listeningServers[index].ln = ln
	}

	errChan := make(chan error, len(listeningServers))
	for _, item := range listeningServers {
		go func(item *listeningServer) {
			if err := item.srv.Serve(item.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errChan <- fmt.Errorf("[%s] 监听 %s 出错：%w", item.name, item.ln.Addr(), err)
			}
		}(item)
	}
	logging.Infof("MediaWarp 启动成功，已监听 %d 个端口", len(listeningServers))

	signChan := make(chan os.Signal, 1)
	signal.Notify(signChan, syscall.SIGINT, syscall.SIGTERM)

	exitCode := 0
	select {
	case sig := <-signChan:
		logging.Info("MediaWarp 正在退出，信号：", sig)
	case err := <-errChan:
		logging.Error("MediaWarp 运行出错：", err)
		exitCode = 1
	}

	// 每个实例独立超时，避免第一个实例耗尽全部退出预算
	var wg sync.WaitGroup
	for _, item := range listeningServers {
		wg.Add(1)
		go func(item *listeningServer) {
			defer wg.Done()
			if prefetchService := item.mediaServerHandler.GetPrefetchService(); prefetchService != nil {
				prefetchService.StopAll()
			}
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := item.srv.Shutdown(shutdownCtx); err != nil {
				logging.Warningf("关闭监听 %s 失败：%v", item.name, err)
			}
		}(item)
	}
	wg.Wait()

	return exitCode
}
