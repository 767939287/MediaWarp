package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/AkimioJR/MediaWarp/constants"

	"gopkg.in/yaml.v3"
)

var (
	version = VersionInfo{
		AppVersion: appVersion,
		CommitHash: commitHash,
		BuildDate:  parseBuildTime(buildDate),
		GoVersion:  runtime.Version(),
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
	}

	Servers      []MediaServerSetting // 上游媒体服务器列表（每台服务器独立监听端口）
	Logger       LoggerSetting        // 日志设置
	Cache        CacheSetting         // 缓存设置
	Web          WebSetting           // Web服务器设置
	ClientFilter ClientFilterSetting  // 客户端过滤设置
	HTTPStrm     HTTPStrmSetting      // HTTPSTRM设置
	AlistStrm    AlistStrmSetting     // AlistStrm设置
	Subtitle     SubtitleSetting      // 字幕设置
	Prefetch     PrefetchSetting      // 预提取设置
)

// 获取版本信息
func Version() *VersionInfo {
	return &version
}

// 配置文件目录
func ConfigDir() string {
	return "config"
}

// 配置文件路径
func ConfigPath() string {
	return filepath.Join(ConfigDir(), "config.yaml")
}

// 获取日志目录
//
// 总日志目录
// ./logs
func LogDir() string {
	return "logs"
}

// 获取日志目录
//
// 带有日期
// ./logs/2024-9-29
func LogDirWithDate() string {
	return filepath.Join(LogDir(), time.Now().Format("2006-1-2"))
}

// 访问日志文件路径
func AccessLogPath() string {
	return filepath.Join(LogDirWithDate(), "access.log")
}

// 服务日志文件路径
func ServiceLogPath() string {
	return filepath.Join(LogDirWithDate(), "service.log")
}

// 静态资源文件目录
//
// 用户自定义静态文件存放地址
func CostomDir() string {
	return "custom"
}

// MediaWarp监听地址
//
// 监听所有网卡
func ListenAddr(port uint16) string {
	return fmt.Sprintf(":%d", port)
}

// 初始化configManager
func Init(path string) error {
	if err := loadConfig(path); err != nil {
		return err
	}
	if err := createDir(); err != nil {
		return err
	}
	return nil
}

// 读取并解析配置文件
func loadConfig(path string) error {
	var s Setting
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取配置文件失败: %v", err)
	}
	err = yaml.Unmarshal(data, &s)
	if err != nil {
		return fmt.Errorf("解析配置文件失败: %v", err)
	}

	servers, err := normalizeMediaServers(s.Servers)
	if err != nil {
		return err
	}

	if err := validateLoggerLevel(s.Logger.Level); err != nil {
		return err
	}

	Servers = servers
	Logger = s.Logger
	Cache = s.Cache
	Web = s.Web
	ClientFilter = s.ClientFilter
	HTTPStrm = s.HTTPStrm
	AlistStrm = s.AlistStrm
	Subtitle = s.Subtitle
	Prefetch = s.Prefetch
	if Prefetch.RefreshInterval <= 0 {
		Prefetch.RefreshInterval = 0.25 // 默认每 25% 视频时长刷新一次
	}
	if Prefetch.RefreshInterval > 1 {
		Prefetch.RefreshInterval = 1 // 刷新间隔不应超过视频本身时长
	}
	if Prefetch.PrefetchCacheTTL <= 0 {
		Prefetch.PrefetchCacheTTL = 2 * time.Hour // 默认预提取缓存有效期 2h
	}
	if Prefetch.PrefetchCacheTTL < time.Second {
		Prefetch.PrefetchCacheTTL = time.Second // bigcache 的 LifeWindow 至少为 1s
	}
	if Prefetch.MaxConcurrentPrefetch <= 0 {
		Prefetch.MaxConcurrentPrefetch = 3
	}
	if Prefetch.MaxConcurrentPrefetch > 64 {
		Prefetch.MaxConcurrentPrefetch = 64
	}
	return nil
}

// 规范化并校验上游媒体服务器列表
//
// 为省略名称的服务器补充默认名称，并检查端口、地址、类型是否合法以及端口是否重复
func normalizeMediaServers(servers []MediaServerSetting) ([]MediaServerSetting, error) {
	if len(servers) == 0 {
		return nil, errors.New("配置文件中未配置任何上游媒体服务器（servers）")
	}

	normalized := make([]MediaServerSetting, 0, len(servers))
	ports := make(map[uint16]string, len(servers))

	for index, server := range servers {
		if server.Name == "" {
			server.Name = fmt.Sprintf("服务器%d", index+1)
		}
		if server.Port == 0 {
			return nil, fmt.Errorf("%s 的监听端口（port）不能为 0", server.Name)
		}
		if err := validateMediaServerAddr(server); err != nil {
			return nil, err
		}
		switch server.Type {
		case constants.EMBY, constants.JELLYFIN, constants.FNTV:
		default:
			return nil, fmt.Errorf("%s 的媒体服务器类型（type）不支持：%s", server.Name, server.Type)
		}
		if existName, ok := ports[server.Port]; ok {
			return nil, fmt.Errorf("%s 与 %s 的监听端口（port）重复：%d", existName, server.Name, server.Port)
		}
		ports[server.Port] = server.Name
		normalized = append(normalized, server)
	}

	return normalized, nil
}

// 校验日志级别
func validateLoggerLevel(level string) error {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "debug", "info", "warn", "warning", "error":
		return nil
	default:
		return fmt.Errorf("log.level 不支持：%s（可选：debug、info、warn、error）", level)
	}
}

// 校验媒体服务器地址
//
// 要求是 http(s)://host[:port] 形式，避免缺少协议头导致运行期才暴露错误
func validateMediaServerAddr(server MediaServerSetting) error {
	if server.ADDR == "" {
		return fmt.Errorf("%s 的媒体服务器地址（addr）不能为空", server.Name)
	}
	parsed, err := url.Parse(server.ADDR)
	if err != nil {
		return fmt.Errorf("%s 的媒体服务器地址（addr）无效：%v", server.Name, err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%s 的媒体服务器地址（addr）必须是 http(s)://host[:port] 形式：%s", server.Name, server.ADDR)
	}
	return nil
}

// 创建文件夹
func createDir() error {
	if err := os.MkdirAll(ConfigDir(), os.ModePerm); err != nil {
		return fmt.Errorf("创建配置文件夹失败: %v", err)
	}
	if err := os.MkdirAll(LogDir(), os.ModePerm); err != nil {
		return fmt.Errorf("创建日志文件夹失败: %v", err)
	}
	if err := os.MkdirAll(CostomDir(), os.ModePerm); err != nil {
		return fmt.Errorf("创建自定义静态资源文件夹失败: %v", err)
	}
	return nil
}
