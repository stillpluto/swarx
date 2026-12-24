package main

import (
	"net"
	"slices"
	"strconv"
	"strings"
)

var proxyEnvKeys = []string{
	"HTTP_PROXY", "http_proxy",
	"HTTPS_PROXY", "https_proxy",
	"ALL_PROXY", "all_proxy",
}

func hasExplicitProxy(environ []string) bool {
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if slices.Contains(proxyEnvKeys, k) {
			return true
		}
	}
	return false
}

// parseScutilProxy extracts standard HTTP_PROXY, HTTPS_PROXY, ALL_PROXY, and
// NO_PROXY values from `scutil --proxy` output. It preserves existingNoProxy
// and always includes loopback addresses so local IPC/directory services stay
// direct.
func parseScutilProxy(output, existingNoProxy string) map[string]string {
	values := make(map[string]string)
	var exceptions []string
	inExceptions := false
	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if inExceptions {
			if trimmed == "}" {
				inExceptions = false
				continue
			}
			if _, val, ok := strings.Cut(trimmed, ":"); ok {
				if item := strings.TrimSpace(val); item != "" && !strings.HasPrefix(item, "<") {
					exceptions = append(exceptions, item)
				}
			}
			continue
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if key == "ExceptionsList" && strings.Contains(val, "<array>") {
			inExceptions = true
			continue
		}
		values[key] = val
	}

	out := make(map[string]string)
	if values["HTTPEnable"] == "1" {
		if endpoint := formatProxyURL("http", values["HTTPProxy"], values["HTTPPort"]); endpoint != "" {
			out["HTTP_PROXY"] = endpoint
		}
	}
	if values["HTTPSEnable"] == "1" {
		if endpoint := formatProxyURL("http", values["HTTPSProxy"], values["HTTPSPort"]); endpoint != "" {
			out["HTTPS_PROXY"] = endpoint
		}
	}
	if len(out) == 0 && values["SOCKSEnable"] == "1" {
		if endpoint := formatProxyURL("socks5", values["SOCKSProxy"], values["SOCKSPort"]); endpoint != "" {
			out["ALL_PROXY"] = endpoint
		}
	}
	if len(out) == 0 {
		return nil
	}

	var noProxy []string
	addNoProxy := func(raw string) {
		for part := range strings.SplitSeq(raw, ",") {
			p := strings.TrimSpace(part)
			if p != "" && !slices.Contains(noProxy, p) {
				noProxy = append(noProxy, p)
			}
		}
	}
	addNoProxy(existingNoProxy)
	addNoProxy("127.0.0.1,localhost")
	for _, ex := range exceptions {
		addNoProxy(ex)
	}
	out["NO_PROXY"] = strings.Join(noProxy, ",")
	return out
}

func formatProxyURL(scheme, host, port string) string {
	host = strings.TrimSpace(host)
	port = strings.TrimSpace(port)
	if host == "" {
		return ""
	}
	if strings.Contains(host, "://") {
		return host
	}
	if port != "" {
		if p, err := strconv.Atoi(port); err == nil && p > 0 {
			return scheme + "://" + net.JoinHostPort(host, port)
		}
	}
	return scheme + "://" + host
}
