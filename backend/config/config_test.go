package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 裸配置应能在没有 master.key 文件时成功加载。新架构不再向 config.json 写密文，
// 模型组/token/密钥统一走 SQLite，因此 config.json 永远是零密文的瘦 bootstrap。
func TestLoadBareConfigWithoutMasterKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{
  "host": "127.0.0.1",
  "port": 8765,
  "panelAccessToken": "bare-token",
  "databasePath": "bare.sqlite3",
  "logLevel": "info"
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("bare config should load, got error: %v", err)
	}
	if cfg.PanelAccessToken != "bare-token" {
		t.Fatalf("panelAccessToken not loaded: %q", cfg.PanelAccessToken)
	}
}

func TestLoadHostEnvironmentOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{
  "host": "127.0.0.1"
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	t.Setenv("ELYSIA_API_HOST", "0.0.0.0")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load with host override: %v", err)
	}
	if cfg.GetServer().Host != "0.0.0.0" {
		t.Fatalf("host override not applied: cfg.Host=%q", cfg.Host)
	}

	t.Setenv("ELYSIA_API_HOST", "")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load with empty host override: %v", err)
	}
	if cfg.GetServer().Host != "127.0.0.1" {
		t.Fatalf("empty host override changed configured host: cfg.Host=%q", cfg.Host)
	}
}

// EnsureConfig 在 config.json 不存在时，应自动写入一份带随机
// panelAccessToken 的默认配置并加载返回，created=true。
func TestEnsureConfigCreatesWhenMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	cfg, created, err := EnsureConfig(path)
	if err != nil {
		t.Fatalf("EnsureConfig on missing file should succeed, got: %v", err)
	}
	if !created {
		t.Fatalf("created should be true when file was missing")
	}
	if cfg == nil {
		t.Fatal("cfg should not be nil")
	}

	// 生成的 token 必须非空、且不能是已知占位符 change-me。
	if cfg.PanelAccessToken == "" {
		t.Fatal("generated panelAccessToken should not be empty")
	}
	if cfg.PanelAccessToken == "change-me" {
		t.Fatal("generated token must not be the insecure change-me placeholder")
	}

	// 文件应已落盘（权限断言放宽：Windows 忽略 WriteFile 的 perm 位，
	// 0o600 实际落盘为 0666，仅校验文件存在与可读）。
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config.json should exist after EnsureConfig: %v", err)
	}

	// 落盘的文件应能被再次 Load，且 token 与首次返回一致。
	cfg2, err := Load(path)
	if err != nil {
		t.Fatalf("reloading generated config should succeed: %v", err)
	}
	if cfg2.PanelAccessToken != cfg.PanelAccessToken {
		t.Fatalf("reloaded token mismatch: %q vs %q", cfg2.PanelAccessToken, cfg.PanelAccessToken)
	}
}

// EnsureConfig 在 config.json 已存在时应直接加载，不创建、不覆盖。
func TestEnsureConfigLoadsExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{
  "host": "127.0.0.1",
  "port": 8765,
  "panelAccessToken": "preexisting-token",
  "logLevel": "info"
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, created, err := EnsureConfig(path)
	if err != nil {
		t.Fatalf("EnsureConfig on existing file should succeed: %v", err)
	}
	if created {
		t.Fatal("created should be false when file already exists")
	}
	if cfg.PanelAccessToken != "preexisting-token" {
		t.Fatalf("existing token must be preserved, got %q", cfg.PanelAccessToken)
	}
}

// EnsureConfig 在配置文件存在但解析失败时，应返回错误且不覆盖原文件——
// 只有 genuinely missing（not-exist）才自举，避免静默吞掉合法的解析错误。
func TestEnsureConfigParseErrorNotAutoCreated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	bad := []byte("{ not valid json")
	if err := os.WriteFile(path, bad, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, created, err := EnsureConfig(path)
	if err == nil {
		t.Fatal("EnsureConfig should return an error on unparseable config")
	}
	if created {
		t.Fatal("created should be false on parse error")
	}
	if cfg != nil {
		t.Fatal("cfg should be nil on parse error")
	}

	// 原文件应保持不变，不被覆盖为默认配置。
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back config: %v", err)
	}
	if string(got) != string(bad) {
		t.Fatalf("parse-error file must not be overwritten; got %q", got)
	}
}

// 面板令牌校验：空令牌/未配置拒绝，空白容错，命中精确匹配。
// constantTimeEqual 仅防时序侧信道，语义上就是精确比较。
func TestIsValidPanelAccessToken(t *testing.T) {
	cfg := &Config{PanelAccessToken: "panel-secret"}

	if !cfg.IsValidPanelAccessToken("panel-secret") {
		t.Fatal("exact token should be valid")
	}
	if cfg.IsValidPanelAccessToken("wrong-token") {
		t.Fatal("wrong token must be rejected")
	}
	if cfg.IsValidPanelAccessToken("") {
		t.Fatal("empty token must be rejected")
	}
	if !cfg.IsValidPanelAccessToken("  panel-secret\t") {
		t.Fatal("surrounding whitespace should be trimmed before comparing")
	}

	empty := &Config{}
	if empty.IsValidPanelAccessToken("panel-secret") {
		t.Fatal("unconfigured panel token must reject everything")
	}
	if empty.IsValidPanelAccessToken("") {
		t.Fatal("unconfigured panel token must reject empty token too")
	}
}

// openBrowserOnStart 三态：不写键 = nil（默认尝试）、显式 true/false 原样读回，
// Save 后落盘不丢失；nil 时 Save 不写键。
func TestOpenBrowserOnStartTriState(t *testing.T) {
	// 宿主的进程级覆盖不能改变配置文件中的偏好。
	t.Setenv("ELYSIA_API_OPEN_BROWSER", "false")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	if err := os.WriteFile(path, []byte(`{"port": 8765}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OpenBrowserOnStart != nil {
		t.Fatalf("absent key must load as nil, got %v", *cfg.OpenBrowserOnStart)
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "openBrowserOnStart") {
		t.Fatalf("nil must not persist the key: %s", raw)
	}
	opened := true
	cfg.OpenBrowserOnStart = &opened
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	if cfg.OpenBrowserOnStart == nil || !*cfg.OpenBrowserOnStart {
		t.Fatal("process override must not persist over configured true")
	}

	closed := false
	cfg.OpenBrowserOnStart = &closed
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.OpenBrowserOnStart == nil || *reloaded.OpenBrowserOnStart {
		t.Fatalf("explicit false must round-trip: %#v", reloaded.OpenBrowserOnStart)
	}

	// Reload 必须传播该键：否则 /__reload 后内存仍是 nil，之后任何 Save
	// 都会按「nil 删键」把用户手写的值从 config.json 抹掉。
	reloaded2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := reloaded2.Reload(); err != nil {
		t.Fatal(err)
	}
	if reloaded2.OpenBrowserOnStart == nil || *reloaded2.OpenBrowserOnStart {
		t.Fatalf("Reload must propagate explicit false: %#v", reloaded2.OpenBrowserOnStart)
	}
	if err := reloaded2.Save(); err != nil {
		t.Fatal(err)
	}
	persisted, _ := os.ReadFile(path)
	if !strings.Contains(string(persisted), `"openBrowserOnStart": false`) {
		t.Fatalf("explicit false must survive reload + save: %s", persisted)
	}

	// 删键 → Reload → 内存归 nil（下次 Save 不复活旧键）。
	if err := os.WriteFile(path, []byte(`{"port": 8765}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reloaded2.Reload(); err != nil {
		t.Fatal(err)
	}
	if reloaded2.OpenBrowserOnStart != nil {
		t.Fatalf("removed key must reload as nil, got %v", *reloaded2.OpenBrowserOnStart)
	}
}

func TestGetDBEncryptionKeyConcurrentColdStartImmutableAndReload(t *testing.T) {
	t.Setenv("ELYSIA_API_MASTER_KEY", "")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	keyPath := filepath.Join(dir, "keys", ".master-key")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	content := `{"host":"127.0.0.1","port":8765,"secretKeyPath":"keys/.master-key"}`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	results := make([][]byte, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = cfg.GetDBEncryptionKey()
		}(i)
	}
	close(start)
	wg.Wait()

	persisted, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read persisted key: %v", err)
	}
	expected := bytes.TrimSpace(persisted)
	if len(expected) == 0 {
		t.Fatal("expected persisted key to be non-empty")
	}
	for i, got := range results {
		if !bytes.Equal(got, expected) {
			t.Fatalf("worker %d key = %q, want %q", i, got, expected)
		}
	}

	// Mutating a returned slice must not corrupt the cached key.
	mutated := cfg.GetDBEncryptionKey()
	mutated[0] ^= 0xff
	if got := cfg.GetDBEncryptionKey(); !bytes.Equal(got, expected) {
		t.Fatalf("cached key corrupted after caller mutation: %q vs %q", got, expected)
	}

	// Reloading config must clear the cached key so rotation at the same path takes effect.
	rotated := []byte("rotated-master-key-value-for-reload-test")
	if err := os.WriteFile(keyPath, rotated, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetDBEncryptionKey(); !bytes.Equal(got, rotated) {
		t.Fatalf("key after Reload = %q, want %q", got, rotated)
	}
}
