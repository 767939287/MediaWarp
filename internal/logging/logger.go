package logging

import (
	"fmt"
	"io"
	"strings"

	"github.com/AkimioJR/MediaWarp/internal/config"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
)

var (
	accessLogger  = logrus.New() // 访问日志
	serviceLogger = logrus.New() // 服务日志

	forcedLevel logrus.Level // 由 --debug 等强制指定的级别，非 0 时优先于配置文件
)

func init() {
	accessLogger.SetFormatter(&LoggerAccessFormatter{})
	serviceLogger.SetFormatter(&LoggerServiceFormatter{})
}

func Init() {
	serviceLogger.SetReportCaller(false) // 关闭报告调用方

	level := parseLevel(config.Logger.Level)
	if forcedLevel != 0 { // 命令行 --debug 优先于配置文件
		level = forcedLevel
	}
	accessLogger.SetLevel(level)
	serviceLogger.SetLevel(level)

	if !config.Logger.AccessLogger.Console { // 访问日志不输出到终端
		accessLogger.Out = io.Discard
	}

	if !config.Logger.ServiceLogger.Console { // 服务日志不输出到终端
		serviceLogger.Out = io.Discard
	}

	if config.Logger.AccessLogger.File {
		accessLogger.AddHook(NewLoggerFileHook(false))
	}

	if config.Logger.ServiceLogger.File {
		serviceLogger.AddHook(NewLoggerFileHook(true))
	}
}

// 访问日志
//
// 默认日志级别为 Info
func AccessLogf(format string, args ...any) {
	accessLogger.Info(fmt.Sprintf(format, args...))
}

func AccessDebug(ctx *gin.Context, args ...any) {
	accessLogger.Debug(formatAccessLog(ctx, logrus.DebugLevel, fmt.Sprint(args...)))
}

func AccessDebugf(ctx *gin.Context, format string, args ...any) {
	accessLogger.Debug(formatAccessLog(ctx, logrus.DebugLevel, fmt.Sprintf(format, args...)))
}

func AccessWarning(ctx *gin.Context, args ...any) {
	accessLogger.Warning(formatAccessLog(ctx, logrus.WarnLevel, fmt.Sprint(args...)))
}

func AccessWarningf(ctx *gin.Context, format string, args ...any) {
	accessLogger.Warning(formatAccessLog(ctx, logrus.WarnLevel, fmt.Sprintf(format, args...)))
}

// 服务日志
//
// Debug 级别日志
func Debug(args ...any) {
	serviceLogger.Debug(args...)
}

func Debugf(format string, args ...any) {
	serviceLogger.Debugf(format, args...)
}

// 服务日志
//
// Info 级别日志
func Info(args ...any) {
	serviceLogger.Info(args...)
}

func Infof(format string, args ...any) {
	serviceLogger.Infof(format, args...)
}

// 服务日志
//
// Warning 级别日志
func Warning(args ...any) {
	serviceLogger.Warning(args...)
}

func Warningf(format string, args ...any) {
	serviceLogger.Warningf(format, args...)
}

// 服务日志
//
// Error 级别日志
func Error(args ...any) {
	serviceLogger.Error(args...)
}

func Errorf(format string, args ...any) {
	serviceLogger.Errorf(format, args...)
}

// 解析配置中的日志级别，无法识别时回退为 Info
func parseLevel(value string) logrus.Level {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return logrus.DebugLevel
	case "warn", "warning":
		return logrus.WarnLevel
	case "error":
		return logrus.ErrorLevel
	default:
		return logrus.InfoLevel
	}
}

// 服务日志
//
// 设置日志级别（会覆盖配置文件中的 log.level）
func SetLevel(level logrus.Level) {
	forcedLevel = level
	accessLogger.SetLevel(level)
	serviceLogger.SetLevel(level)
}
