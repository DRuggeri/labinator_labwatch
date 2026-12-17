package routerman

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestConnectToWifiNetwork(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request JsonRpcRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		if r.URL.Path == "/cgi-bin/luci/rpc/auth" {
			writeRPCResponse(t, w, request.ID, "test-session")
			return
		}
		if r.URL.Path != "/cgi-bin/luci/rpc/sys" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if request.Method != "exec" {
			t.Fatalf("unexpected method: %s", request.Method)
		}
		writeRPCResponse(t, w, request.ID, "")
	}))
	defer server.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager, err := NewRouterManager(Config{
		BaseURL:       server.URL,
		Username:      "root",
		Password:      "secret",
		Timeout:       time.Second,
		WifiDevice:    "radio1",
		WifiInterface: "sta1",
	}, logger)
	if err != nil {
		t.Fatalf("NewRouterManager: %v", err)
	}
	manager.networkCache["Lab's Network"] = WiFiScanResult{
		SSID: "Lab's Network",
		Encryption: EncryptionInfo{
			Enabled:        true,
			WPA:            []int{2},
			Authentication: []string{"psk"},
		},
	}

	result, err := manager.ConnectToWifiNetwork(context.Background(), "Lab's Network", "pa' ss")
	if err != nil {
		t.Fatalf("ConnectToWifiNetwork: %v", err)
	}
	if !result.Success {
		t.Fatalf("expected success: %+v", result)
	}
}

func TestConnectToWifiNetworkCommand(t *testing.T) {
	tests := []struct {
		name       string
		ssid       string
		password   string
		encryption EncryptionInfo
		want       []string
		notWant    []string
	}{
		{
			name:     "open network",
			ssid:     "Open Network",
			password: "",
			encryption: EncryptionInfo{
				Enabled: false,
			},
			want: []string{
				"wireless.sta1.ssid='Open Network'",
				"wireless.sta1.encryption='none'",
				"uci -q del wireless.sta1.key",
				"uci -q del wireless.sta1.ieee80211w",
				"uci commit wireless",
			},
		},
		{
			name:     "WPA2 network",
			ssid:     "Lab's Network",
			password: "pa' ss",
			encryption: EncryptionInfo{
				Enabled:        true,
				WPA:            []int{2},
				Authentication: []string{"psk"},
			},
			want: []string{
				"wireless.sta1.ssid='Lab'\"'\"'s Network'",
				"wireless.sta1.encryption='psk2'",
				"wireless.sta1.key='pa'\"'\"' ss'",
				"uci -q del wireless.sta1.ieee80211w",
				"uci commit wireless",
			},
		},
		{
			name:     "WPA3 network",
			ssid:     "WPA3 Network",
			password: "password",
			encryption: EncryptionInfo{
				Enabled:        true,
				WPA:            []int{2, 3},
				Authentication: []string{"sae"},
			},
			want: []string{
				"wireless.sta1.encryption='sae'",
				"wireless.sta1.key='password'",
				"wireless.sta1.ieee80211w='2'",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var command string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request JsonRpcRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatalf("decode request: %v", err)
				}
				if r.URL.Path == "/cgi-bin/luci/rpc/auth" {
					writeRPCResponse(t, w, request.ID, "test-session")
					return
				}
				params, ok := request.Params.([]interface{})
				if !ok || len(params) != 1 {
					t.Fatalf("unexpected params: %#v", request.Params)
				}
				command, ok = params[0].(string)
				if !ok {
					t.Fatalf("unexpected command type: %T", params[0])
				}
				writeRPCResponse(t, w, request.ID, "")
			}))
			defer server.Close()

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			manager, err := NewRouterManager(Config{
				BaseURL:       server.URL,
				Username:      "root",
				Password:      "secret",
				Timeout:       time.Second,
				WifiInterface: "sta1",
			}, logger)
			if err != nil {
				t.Fatalf("NewRouterManager: %v", err)
			}
			manager.networkCache[tt.ssid] = WiFiScanResult{
				SSID:       tt.ssid,
				Encryption: tt.encryption,
			}

			result, err := manager.ConnectToWifiNetwork(context.Background(), tt.ssid, tt.password)
			if err != nil {
				t.Fatalf("ConnectToWifiNetwork: %v", err)
			}
			if !result.Success {
				t.Fatalf("expected success: %+v", result)
			}
			for _, want := range tt.want {
				if !strings.Contains(command, want) {
					t.Errorf("command missing %q: %s", want, command)
				}
			}
			for _, notWant := range tt.notWant {
				if strings.Contains(command, notWant) {
					t.Errorf("command unexpectedly contains %q: %s", notWant, command)
				}
			}
		})
	}
}

func TestConnectToWifiNetworkRequiresSSID(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager := &RouterManager{
		log: logger,
		config: Config{
			WifiDevice:    "radio0",
			WifiInterface: "sta0",
		},
	}

	if _, err := manager.ConnectToWifiNetwork(context.Background(), "", "password"); err == nil {
		t.Fatal("expected SSID validation error")
	}
}

func TestConnectToWifiNetworkRequiresScannedNetwork(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager := &RouterManager{
		log:          logger,
		networkCache: make(map[string]WiFiScanResult),
		config:       Config{WifiInterface: "sta0"},
	}

	if _, err := manager.ConnectToWifiNetwork(context.Background(), "Missing Network", "password"); err == nil {
		t.Fatal("expected scanned-network cache error")
	}
}

func TestConnectToWifiNetworkRequiresPassword(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager := &RouterManager{
		log: logger,
		networkCache: map[string]WiFiScanResult{
			"Secure Network": {
				SSID: "Secure Network",
				Encryption: EncryptionInfo{
					Enabled:        true,
					WPA:            []int{2},
					Authentication: []string{"psk"},
				},
			},
		},
		config: Config{WifiInterface: "sta0"},
	}

	if _, err := manager.ConnectToWifiNetwork(context.Background(), "Secure Network", ""); err == nil {
		t.Fatal("expected password validation error")
	}
}

func TestNewRouterManagerRejectsInvalidUCIName(t *testing.T) {
	tests := []struct {
		name    string
		config  Config
		wantErr string
	}{
		{
			name: "invalid interface",
			config: Config{
				BaseURL:       "https://router",
				Username:      "root",
				Password:      "secret",
				WifiInterface: "sta;rm",
			},
			wantErr: "invalid WiFi interface name",
		},
		{
			name: "invalid device",
			config: Config{
				BaseURL:       "https://router",
				Username:      "root",
				Password:      "secret",
				WifiDevice:    "radio/0",
				WifiInterface: "sta0",
			},
			wantErr: "invalid WiFi device name",
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewRouterManager(tt.config, logger)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func writeRPCResponse(t *testing.T, w http.ResponseWriter, id int, result string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(JsonRpcResponse{
		JsonRpc: "2.0",
		ID:      id,
		Result:  result,
	}); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}
