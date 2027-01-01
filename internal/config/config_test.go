package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSetDefaults(t *testing.T) {
	cfg := Config{}
	setDefaults(&cfg)
	want := Config{
		ReconnectInterval: 1, ReconnectMaxInterval: 30, SessionTimeout: 300, BufferSize: 65536, MaxPacketSize: 65536, LogLevel: "info",
		UpstreamCrypto: CryptoConfig{Type: "none"}, DownstreamCrypto: CryptoConfig{Type: "none"},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("defaults:\n got %+v\nwant %+v", cfg, want)
	}
}

func TestSetDefaultsNormalizesReconnect(t *testing.T) {
	cfg := Config{ReconnectInterval: 10, ReconnectMaxInterval: 3, ReconnectJitterMs: -1}
	setDefaults(&cfg)
	if cfg.ReconnectMaxInterval != 10 || cfg.ReconnectJitterMs != 0 {
		t.Fatalf("max=%d jitter=%d", cfg.ReconnectMaxInterval, cfg.ReconnectJitterMs)
	}
}

// 旧配置里可能残留已内置化的调优字段，必须能正常加载并被忽略。
func TestLoadIgnoresTuningFieldsFromJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.json")
	data := []byte(`{
  "mode":"client",
  "listen_addr":"0.0.0.0:51820",
  "server_upstream":"127.0.0.1:9001",
  "server_downstream":"127.0.0.1:9002",
  "upstream_queue_size":1,
  "upstream_batch_max_packets":1,
  "upstream_lane_count":99,
  "downstream_lane_count":99,
  "heartbeat_interval_ms":99,
  "upstream_stripe_enabled":true,
  "upstream_reorder_window":1
}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !cfg.IsClient() || cfg.ListenAddr != "0.0.0.0:51820" || cfg.ServerDownstream != "127.0.0.1:9002" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

// 仓库自带的模板是对用户的承诺：字段名与取值含义不得改变。
func TestShippedTemplates(t *testing.T) {
	client, err := Load("../../client_config.json")
	if err != nil {
		t.Fatal(err)
	}
	none := CryptoConfig{Type: "none"}
	wantClient := &Config{
		Mode: "client", ListenAddr: "0.0.0.0:51820", ServerUpstream: "100.10.0.1:9001", ServerDownstream: "100.10.0.1:9002",
		ReconnectInterval: 1, ReconnectMaxInterval: 16, ReconnectJitterMs: 250, SessionTimeout: 300, BufferSize: 4194304,
		MaxPacketSize: 1500, LogLevel: "info", UpstreamCrypto: none, DownstreamCrypto: none,
	}
	if !reflect.DeepEqual(client, wantClient) {
		t.Fatalf("client template:\n got %+v\nwant %+v", client, wantClient)
	}
	server, err := Load("../../server_config.json")
	if err != nil {
		t.Fatal(err)
	}
	wantServer := &Config{
		Mode: "server", UpstreamPort: ":9001", DownstreamPort: ":9002", BackendAddr: "127.0.0.1:51820",
		ReconnectInterval: 5, ReconnectMaxInterval: 30, SessionTimeout: 300, BufferSize: 4194304, MaxPacketSize: 65536, LogLevel: "info",
		UpstreamCrypto: none, DownstreamCrypto: none,
	}
	if !reflect.DeepEqual(server, wantServer) {
		t.Fatalf("server template:\n got %+v\nwant %+v", server, wantServer)
	}
}
