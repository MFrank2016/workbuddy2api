package main

import "testing"

// 老配置（无 upstream.cn_chat_base）保留空值 = 内置 CN base，零回归。
func TestCNChatBaseDefaultKeepsBuiltin(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Upstream.CNChatBase != "" {
		t.Fatalf("CNChatBase=%q want empty (builtin)", cfg.Upstream.CNChatBase)
	}
}

func TestCNChatBaseOverride(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"upstream":{"cn_chat_base":"https://www.workbuddy.cn"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Upstream.CNChatBase != "https://www.workbuddy.cn" {
		t.Fatalf("CNChatBase=%q want override", cfg.Upstream.CNChatBase)
	}
}
