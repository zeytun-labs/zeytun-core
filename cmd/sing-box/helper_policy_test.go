package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// A trimmed copy of what the Zeytun app generates: mixed + tun inbounds,
// URL paths in transports and DoH servers, process_path matchers, and
// loopback control listeners.
const helperAppConfig = `{
  "log": {"level": "info", "output": "stdout", "timestamp": true},
  "dns": {"servers": [
    {"type": "https", "tag": "remote", "server": "1.1.1.1", "path": "/dns-query"},
    {"type": "local", "tag": "local"}
  ]},
  "inbounds": [
    {"type": "mixed", "tag": "mixed-in", "listen": "127.0.0.1", "listen_port": 6060},
    {"type": "tun", "tag": "tun-in", "address": ["172.19.0.1/30"], "auto_route": true}
  ],
  "outbounds": [
    {"type": "vless", "tag": "proxy-a", "server": "example.com", "server_port": 443,
     "uuid": "00000000-0000-0000-0000-000000000000",
     "transport": {"type": "ws", "path": "/console"}, "tcp_multi_path": false},
    {"type": "selector", "tag": "proxy", "outbounds": ["proxy-a"]},
    {"type": "direct", "tag": "direct"}
  ],
  "route": {
    "rules": [{"process_path": ["/Applications/Safari.app/Contents/MacOS/Safari"], "outbound": "direct"}],
    "rule_set": [{"type": "remote", "tag": "ads", "format": "binary", "url": "https://example.com/ads.srs"}]
  },
  "services": [{"type": "api", "listen": "127.0.0.1", "listen_port": 9999}],
  "experimental": {
    "cache_file": {"enabled": true, "path": "cache.db"},
    "clash_api": {"external_controller": "127.0.0.1:9090", "secret": "s"},
    "v2ray_api": {"listen": "127.0.0.1:10085"}
  }
}`

func TestHelperPolicyAcceptsTheAppConfig(t *testing.T) {
	out, err := validateHelperConfig([]byte(helperAppConfig))
	if err != nil {
		t.Fatalf("app config refused: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal(err)
	}
	cache := root["experimental"].(map[string]any)["cache_file"].(map[string]any)
	if cache["path"] != helperCacheFile {
		t.Fatalf("cache path not pinned: %v", cache["path"])
	}
}

func TestHelperPolicyPinsAMissingCachePath(t *testing.T) {
	out, err := validateHelperConfig([]byte(`{"experimental":{"cache_file":{"enabled":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"path":"cache.db"`) {
		t.Fatalf("cache path not pinned: %s", out)
	}
}

func TestHelperPolicyRejectsFileAndNetworkEscapes(t *testing.T) {
	cases := map[string]string{
		"log file":              `{"log":{"output":"/etc/zshrc"}}`,
		"absolute cache":        `{"experimental":{"cache_file":{"enabled":true,"path":"/etc/sudoers.d/x"}}}`,
		"relative cache escape": `{"experimental":{"cache_file":{"path":"../x.db"}}}`,
		"local rule-set":        `{"route":{"rule_set":[{"type":"local","tag":"x","path":"/etc/hosts"}]}}`,
		"remote rule-set path":  `{"route":{"rule_set":[{"type":"remote","tag":"x","url":"https://e","path":"/tmp/x"}]}}`,
		"geoip db":              `{"route":{"geoip":{"path":"/tmp/geo.db"}}}`,
		"tls key file":          `{"outbounds":[{"type":"trojan","tag":"t","tls":{"enabled":true,"certificate_path":"/etc/master.passwd"}}]}`,
		"ssh key":               `{"outbounds":[{"type":"ssh","tag":"s"}]}`,
		"tor binary":            `{"outbounds":[{"type":"tor","tag":"t"}]}`,
		"openconnect wrapper":   `{"outbounds":[{"type":"openconnect","tag":"o"}]}`,
		"hosts file":            `{"dns":{"servers":[{"type":"hosts","tag":"h","path":["/etc/hosts"]}]}}`,
		"dhcp leases":           `{"route":{"dhcp_lease_files":["/var/db/x"]}}`,
		"state directory":       `{"endpoints":[{"type":"wireguard","tag":"w","state_directory":"/tmp/x"}]}`,
		"external ui":           `{"experimental":{"clash_api":{"external_controller":"127.0.0.1:9090","external_ui":"/tmp/ui"}}}`,
		"ui download":           `{"experimental":{"clash_api":{"external_controller":"127.0.0.1:9090","external_ui_download_url":"https://e"}}}`,
		"public controller":     `{"experimental":{"clash_api":{"external_controller":"0.0.0.0:9090"}}}`,
		"public v2ray api":      `{"experimental":{"v2ray_api":{"listen":"192.168.1.2:10085"}}}`,
		"public grpc api":       `{"services":[{"type":"api","listen":"0.0.0.0","listen_port":9999}]}`,
		"api dashboard":         `{"services":[{"type":"api","listen":"127.0.0.1","listen_port":9999,"dashboard":"/tmp/ui"}]}`,
		"other service":         `{"services":[{"type":"ccm","tag":"c"}]}`,
		"redirect inbound":      `{"inbounds":[{"type":"redirect","tag":"r"}]}`,
		"trailing data":         `{} {}`,
		"not an object":         `[]`,
	}
	for name, config := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := validateHelperConfig([]byte(config)); err == nil {
				t.Fatalf("accepted %s", config)
			}
		})
	}
}
