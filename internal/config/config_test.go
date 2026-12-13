package config

import (
	"testing"

	"github.com/AkimioJR/MediaWarp/constants"

	"gopkg.in/yaml.v3"
)

func TestNormalizeMediaServersEmpty(t *testing.T) {
	if _, err := normalizeMediaServers(nil); err == nil {
		t.Fatal("空的 servers 列表应当返回错误")
	}
}

func TestNormalizeMediaServersDefaultNameAndPortOrder(t *testing.T) {
	servers := []MediaServerSetting{
		{Port: 9000, Type: constants.EMBY, ADDR: "http://emby.local:8096", AUTH: "key1"},
		{Name: "jellyfin", Port: 9001, Type: constants.JELLYFIN, ADDR: "http://jf.local:8096", AUTH: "key2"},
	}

	normalized, err := normalizeMediaServers(servers)
	if err != nil {
		t.Fatalf("校验合法配置失败：%v", err)
	}
	if len(normalized) != 2 {
		t.Fatalf("期望 2 台服务器，实际 %d 台", len(normalized))
	}
	if normalized[0].Name != "服务器1" {
		t.Errorf("未填写的名称应当补默认值，实际为 %q", normalized[0].Name)
	}
	if normalized[1].Name != "jellyfin" {
		t.Errorf("已填写的名称不应被覆盖，实际为 %q", normalized[1].Name)
	}
	if normalized[0].Port != 9000 || normalized[1].Port != 9001 {
		t.Errorf("端口顺序或取值错误：%d, %d", normalized[0].Port, normalized[1].Port)
	}
}

func TestNormalizeMediaServersInvalid(t *testing.T) {
	tests := []struct {
		name    string
		servers []MediaServerSetting
	}{
		{
			name:    "端口为 0",
			servers: []MediaServerSetting{{Type: constants.EMBY, ADDR: "http://emby.local:8096"}},
		},
		{
			name:    "地址为空",
			servers: []MediaServerSetting{{Port: 9000, Type: constants.EMBY}},
		},
		{
			name: "端口重复",
			servers: []MediaServerSetting{
				{Port: 9000, Type: constants.EMBY, ADDR: "http://emby.local:8096"},
				{Port: 9000, Type: constants.JELLYFIN, ADDR: "http://jf.local:8096"},
			},
		},
		{
			name:    "不支持的类型",
			servers: []MediaServerSetting{{Port: 9000, Type: constants.PLEX, ADDR: "http://plex.local:32400"}},
		},
		{
			name:    "地址缺少协议头",
			servers: []MediaServerSetting{{Port: 9000, Type: constants.EMBY, ADDR: "localhost:8096"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := normalizeMediaServers(tt.servers); err == nil {
				t.Fatal("期望校验失败，实际通过了校验")
			}
		})
	}
}

func TestSettingUnmarshalServers(t *testing.T) {
	data := []byte(`
servers:
  - name: emby-a
    port: 9000
    type: Emby
    addr: http://127.0.0.1:8096
    auth: key-a
  - port: 9001
    type: Jellyfin
    addr: http://127.0.0.1:8097
    auth: key-b
`)

	var s Setting
	if err := yaml.Unmarshal(data, &s); err != nil {
		t.Fatalf("解析 YAML 失败：%v", err)
	}
	if len(s.Servers) != 2 {
		t.Fatalf("期望解析出 2 台服务器，实际 %d 台", len(s.Servers))
	}
	if s.Servers[0].Type != constants.EMBY || s.Servers[1].Type != constants.JELLYFIN {
		t.Errorf("服务器类型解析错误：%s, %s", s.Servers[0].Type, s.Servers[1].Type)
	}
}

func TestServerSettingRequiresType(t *testing.T) {
	data := []byte(`
servers:
  - name: emby-a
    port: 9000
    addr: http://127.0.0.1:8096
    auth: key-a
`)

	var s Setting
	if err := yaml.Unmarshal(data, &s); err == nil {
		t.Fatal("缺少 type 字段时应当返回解析错误")
	}
}

func TestValidateLoggerLevel(t *testing.T) {
	for _, level := range []string{"", "debug", "info", "warn", "warning", "error", "INFO", "Debug"} {
		if err := validateLoggerLevel(level); err != nil {
			t.Errorf("合法日志级别 %q 被拒绝：%v", level, err)
		}
	}
	for _, level := range []string{"verbose", "trace", "1", "内网"} {
		if err := validateLoggerLevel(level); err == nil {
			t.Errorf("非法日志级别 %q 应被拒绝", level)
		}
	}
}
