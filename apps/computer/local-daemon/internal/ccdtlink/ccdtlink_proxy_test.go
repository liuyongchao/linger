package ccdtlink

import "testing"

func TestEnvDropsCredentialedProxies(t *testing.T) {
	manager := &Manager{root: t.TempDir()}
	got := manager.Env(map[string]string{
		"HTTPS_PROXY": "http://relay:secret@127.0.0.1:29559",
		"http_proxy":  "http://relay:secret@127.0.0.1:29559",
		"ALL_PROXY":   "http://127.0.0.1:7890",
		"PATH":        "x",
	})
	if _, ok := got["HTTPS_PROXY"]; ok {
		t.Fatal("带密码的 HTTPS_PROXY 没有被去掉")
	}
	if _, ok := got["http_proxy"]; ok {
		t.Fatal("带密码的 http_proxy 没有被去掉")
	}
	if got["ALL_PROXY"] != "http://127.0.0.1:7890" || got["PATH"] != "x" {
		t.Fatalf("不带密码的代理和其它变量应保留: %v", got)
	}
}
