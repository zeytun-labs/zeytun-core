package main

import (
	"bytes"
	"encoding/json"
	"net"
	"strings"

	E "github.com/sagernet/sing/common/exceptions"
)

// The privileged helper runs whatever config the app hands it as root. The
// app is one process of the logged-in user, and so is anything else that user
// runs, so the root side must not let a config choose files to read, write or
// execute. validateHelperConfig is that gate: it rejects every option that
// names a filesystem path, pins the few the app needs, and keeps control
// listeners on loopback.
//
// It works on the raw JSON tree rather than option.Options because the same
// key means different things in different places ("path" is an HTTP path in
// a v2ray transport but a file in a local rule-set), and a key-level policy
// also catches options added upstream after this file was written.

// helperCacheFile is the only cache_file path allowed: a relative name the
// helper resolves inside its own root-owned run directory.
const helperCacheFile = "cache.db"

var helperInboundTypes = map[string]bool{"mixed": true, "tun": true, "socks": true, "http": true}

var helperServiceTypes = map[string]bool{"api": true}

// Outbound and endpoint types that run external programs, keep state
// directories or read key files by design.
var helperDeniedOutboundTypes = map[string]bool{
	"tor":         true,
	"openconnect": true,
	"openvpn":     true,
	"tailscale":   true,
	"ssh":         true,
}

// Keys that name files no matter where they appear, except the matchers
// below, which compare process paths and never open them.
var helperPathKeyAllowed = map[string]bool{
	"process_path":       true,
	"process_path_regex": true,
}

func isHelperFileKey(key string) bool {
	if helperPathKeyAllowed[key] {
		return false
	}
	return strings.HasSuffix(key, "_path") ||
		key == "directory" || strings.HasSuffix(key, "_directory") ||
		strings.HasSuffix(key, "_file") || strings.HasSuffix(key, "_files") ||
		key == "external_ui"
}

// validateHelperConfig returns the config to stage, or why it was refused.
func validateHelperConfig(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var root map[string]any
	if err := decoder.Decode(&root); err != nil {
		return nil, E.Cause(err, "decode config")
	}
	if decoder.More() {
		return nil, E.New("config has trailing data")
	}
	if err := checkHelperTree(root, nil); err != nil {
		return nil, err
	}
	if err := checkHelperLog(root); err != nil {
		return nil, err
	}
	if err := checkHelperTyped(root, "inbounds", func(kind string) bool { return helperInboundTypes[kind] }); err != nil {
		return nil, err
	}
	if err := checkHelperTyped(root, "services", func(kind string) bool { return helperServiceTypes[kind] }); err != nil {
		return nil, err
	}
	for _, key := range []string{"outbounds", "endpoints"} {
		if err := checkHelperTyped(root, key, func(kind string) bool { return !helperDeniedOutboundTypes[kind] }); err != nil {
			return nil, err
		}
	}
	if err := checkHelperRoute(root); err != nil {
		return nil, err
	}
	if err := checkHelperDNS(root); err != nil {
		return nil, err
	}
	if err := checkHelperServices(root); err != nil {
		return nil, err
	}
	if err := checkHelperExperimental(root); err != nil {
		return nil, err
	}
	return json.Marshal(root)
}

// checkHelperTree rejects file-naming keys anywhere in the tree. Only string
// values count: `tcp_multi_path` is a bool and `cache_file` is an object.
func checkHelperTree(value any, at []string) error {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			next := append(append([]string{}, at...), key)
			if isHelperFileKey(key) && hasHelperString(child) {
				return E.New("refusing file option ", strings.Join(next, "."))
			}
			if err := checkHelperTree(child, next); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := checkHelperTree(child, append(at, "[]")); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasHelperString(value any) bool {
	switch v := value.(type) {
	case string:
		return v != ""
	case []any:
		for _, item := range v {
			if hasHelperString(item) {
				return true
			}
		}
	}
	return false
}

func helperObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func helperObjects(value any) []map[string]any {
	items, _ := value.([]any)
	objects := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if object := helperObject(item); object != nil {
			objects = append(objects, object)
		}
	}
	return objects
}

func helperString(object map[string]any, key string) string {
	value, _ := object[key].(string)
	return value
}

func checkHelperLog(root map[string]any) error {
	logOptions := helperObject(root["log"])
	switch helperString(logOptions, "output") {
	case "", "stdout", "stderr":
		return nil
	default:
		return E.New("refusing log.output: the helper only logs to stdout or stderr")
	}
}

func checkHelperTyped(root map[string]any, key string, allowed func(string) bool) error {
	for _, item := range helperObjects(root[key]) {
		kind := helperString(item, "type")
		if !allowed(kind) {
			return E.New("refusing ", key, " type ", kind)
		}
	}
	return nil
}

func checkHelperRoute(root map[string]any) error {
	route := helperObject(root["route"])
	if route == nil {
		return nil
	}
	for _, key := range []string{"geoip", "geosite"} {
		if helperString(helperObject(route[key]), "path") != "" {
			return E.New("refusing route.", key, ".path")
		}
	}
	for _, ruleSet := range helperObjects(route["rule_set"]) {
		if kind := helperString(ruleSet, "type"); kind != "remote" && kind != "inline" {
			return E.New("refusing rule_set type ", kind, ": only remote and inline rule-sets are allowed")
		}
		if helperString(ruleSet, "path") != "" {
			return E.New("refusing rule_set path")
		}
	}
	return nil
}

func checkHelperDNS(root map[string]any) error {
	for _, server := range helperObjects(helperObject(root["dns"])["servers"]) {
		if helperString(server, "type") == "hosts" && hasHelperString(server["path"]) {
			return E.New("refusing hosts DNS server path")
		}
	}
	return nil
}

func checkHelperServices(root map[string]any) error {
	for _, service := range helperObjects(root["services"]) {
		if service["dashboard"] != nil {
			return E.New("refusing api dashboard: it downloads files")
		}
		if err := checkHelperLoopback("services.listen", helperString(service, "listen")); err != nil {
			return err
		}
	}
	return nil
}

func checkHelperExperimental(root map[string]any) error {
	experimental := helperObject(root["experimental"])
	if experimental == nil {
		return nil
	}
	if cacheFile := helperObject(experimental["cache_file"]); cacheFile != nil {
		if path := helperString(cacheFile, "path"); path != "" && path != helperCacheFile {
			return E.New("refusing experimental.cache_file.path ", path)
		}
		cacheFile["path"] = helperCacheFile
	}
	if clash := helperObject(experimental["clash_api"]); clash != nil {
		if err := checkHelperLoopbackAddress("clash_api.external_controller", helperString(clash, "external_controller")); err != nil {
			return err
		}
		if helperString(clash, "external_ui_download_url") != "" {
			return E.New("refusing clash_api.external_ui_download_url")
		}
	}
	if v2ray := helperObject(experimental["v2ray_api"]); v2ray != nil {
		if err := checkHelperLoopbackAddress("v2ray_api.listen", helperString(v2ray, "listen")); err != nil {
			return err
		}
	}
	return nil
}

// checkHelperLoopbackAddress checks a "host:port" control listener.
func checkHelperLoopbackAddress(name string, address string) error {
	if address == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return E.Cause(err, "parse ", name)
	}
	return checkHelperLoopback(name, host)
}

func checkHelperLoopback(name string, host string) error {
	if host == "" {
		return E.New("refusing ", name, ": it must listen on loopback")
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return E.New("refusing ", name, " ", host, ": it must listen on loopback")
	}
	return nil
}
