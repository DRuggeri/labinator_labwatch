package routerman

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// WifiNetwork represents a WiFi network from OpenWRT
type WifiNetwork struct {
	SSID     string            `json:"ssid"`
	Secured  bool              `json:"secured"`
	Security UCISecurityConfig `json:"uci_security_config"`
	Signal   int               `json:"signal"`
	BSSID    string            `json:"bssid,omitempty"`
}

// RouterManager manages OpenWRT router WiFi operations via JSON-RPC
type RouterManager struct {
	client       *http.Client
	log          *slog.Logger
	sessionID    string
	requestID    int
	networkCache map[string]WiFiScanResult
	config       Config
}

type Config struct {
	BaseURL         string        `yaml:"base-url"`
	Username        string        `yaml:"username"`
	Password        string        `yaml:"password"`
	Timeout         time.Duration `yaml:"timeout"`
	WifiDevice      string        `yaml:"wifi-device"`
	WifiInterface   string        `yaml:"wifi-interface"`
	WifiScanTimeout time.Duration `yaml:"wifi-scan-timeout"`
}

// NewRouterManager creates a new RouterManager instance
func NewRouterManager(config Config, l *slog.Logger) (*RouterManager, error) {
	if config.BaseURL == "" {
		return nil, fmt.Errorf("BaseURL is required")
	}
	if config.Username == "" {
		return nil, fmt.Errorf("Username is required")
	}
	if config.Password == "" {
		return nil, fmt.Errorf("Password is required")
	}
	if config.Timeout == 0 {
		config.Timeout = 5 * time.Second
	}
	if config.WifiScanTimeout == 0 {
		config.WifiScanTimeout = 10 * time.Second
	}
	if config.WifiDevice == "" {
		config.WifiDevice = "radio0"
	}
	if config.WifiInterface == "" {
		config.WifiInterface = "wifi0"
	}
	if !validUCIName(config.WifiInterface) {
		return nil, fmt.Errorf("invalid WiFi interface name %q", config.WifiInterface)
	}
	if !validUCIName(config.WifiDevice) {
		return nil, fmt.Errorf("invalid WiFi device name %q", config.WifiDevice)
	}

	// Create HTTP client with TLS verification disabled
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		},
	}

	m := &RouterManager{
		config:       config,
		client:       client,
		log:          l.With("operation", "routermanager"),
		requestID:    1,
		networkCache: make(map[string]WiFiScanResult),
	}

	err := m.authenticate(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to authenticate: %w", err)
	}

	return m, nil
}

// authenticate performs authentication with OpenWRT LuCI RPC interface
func (m *RouterManager) authenticate(ctx context.Context) error {
	authParams := []interface{}{m.config.Username, m.config.Password}

	response, err := m.makeRPCCall(ctx, "auth", "login", authParams, false, m.config.Timeout)
	if err != nil {
		return fmt.Errorf("authentication request failed: %w", err)
	}

	m.sessionID = response.Result
	m.log.Info("Authentication successful", "sessionID", m.sessionID)

	return nil
}

// GetWifiNetworks retrieves available WiFi networks via LuCI RPC
func (m *RouterManager) GetWifiNetworks(ctx context.Context) ([]WifiNetwork, error) {
	scanParams := []interface{}{
		fmt.Sprintf(`ubus call iwinfo scan {\"device\":\"%s\"}`, m.config.WifiDevice),
	}

	scanResponse, err := m.makeRPCCall(ctx, "sys", "exec", scanParams, true, m.config.WifiScanTimeout)
	if err != nil {
		return nil, fmt.Errorf("scan request failed: %w", err)
	}

	var results WiFiScanResponse
	err = json.Unmarshal([]byte(scanResponse.Result), &results)
	if err != nil {
		return nil, fmt.Errorf("failed parsing scan response: %w", err)
	}

	// Convert to our WiFi network structure
	var networks []WifiNetwork
	for _, item := range results.Results {
		uci := item.Encryption.ToUCIConfig()
		network := WifiNetwork{
			SSID:     item.SSID,
			Secured:  item.Encryption.Enabled,
			Security: uci,
			Signal:   item.Signal,
			BSSID:    item.BSSID,
		}
		networks = append(networks, network)
		if item.SSID != "" {
			m.networkCache[item.SSID] = item
		}
	}

	m.log.Debug("Retrieved WiFi networks", "count", len(networks))
	return networks, nil
}

// ConnectToWifiNetwork connects to a WiFi network via JSON-RPC
func (m *RouterManager) ConnectToWifiNetwork(ctx context.Context, ssid string, password string) (*ConnectResult, error) {
	if ssid == "" {
		return nil, fmt.Errorf("SSID is required")
	}

	network, ok := m.networkCache[ssid]
	if !ok {
		return nil, fmt.Errorf("network is not in the scanned cache - will not connect")
	}

	securityConfig := network.Encryption.ToUCIConfig()
	if securityConfig.Encryption != "none" && securityConfig.Encryption != "owe" && password == "" {
		return nil, fmt.Errorf("password is required for %s network", securityConfig.Encryption)
	}

	m.log.Info("Attempting to connect to WiFi network", "ssid", ssid, "encryption", securityConfig.Encryption)

	iface := m.config.WifiInterface
	var command strings.Builder
	fmt.Fprintf(&command, "uci set wireless.%s.ssid=%s; ", iface, shellQuote(ssid))
	fmt.Fprintf(&command, "uci set wireless.%s.encryption=%s; ", iface, shellQuote(securityConfig.Encryption))

	if securityConfig.Encryption == "none" || securityConfig.Encryption == "owe" {
		fmt.Fprintf(&command, "uci -q del wireless.%s.key; ", iface)
	} else {
		fmt.Fprintf(&command, "uci set wireless.%s.key=%s; ", iface, shellQuote(password))
	}

	if securityConfig.IEEE80211W != "" {
		fmt.Fprintf(&command, "uci set wireless.%s.ieee80211w=%s; ", iface, shellQuote(securityConfig.IEEE80211W))
	} else {
		fmt.Fprintf(&command, "uci -q del wireless.%s.ieee80211w; ", iface)
	}

	command.WriteString("uci commit wireless; ")
	command.WriteString("wifi reload; ")
	command.WriteString("ifup wwan")

	params := []interface{}{command.String()}
	response, err := m.makeRPCCall(ctx, "sys", "exec", params, true, m.config.Timeout)
	if err != nil {
		return nil, fmt.Errorf("WiFi connection request failed: %w", err)
	}

	if strings.TrimSpace(response.Result) != "" {
		m.log.Debug("WiFi connection command output", "output", response.Result)
	}

	result := &ConnectResult{
		Success: true,
		Message: fmt.Sprintf("Successfully configured connection to %s", ssid),
	}
	m.log.Info("WiFi connection configured", "ssid", ssid)
	return result, nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func validUCIName(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') ||
			(char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') ||
			char == '_' || char == '-' {
			continue
		}
		return false
	}
	return true
}

// makeRPCCall tickles the RPC API
func (m *RouterManager) makeRPCCall(ctx context.Context, endpoint, method string, params []interface{}, useAuth bool, timeout time.Duration) (*JsonRpcResponse, error) {
	m.requestID++

	// Prepare JSON-RPC request
	request := JsonRpcRequest{
		JsonRpc: "2.0",
		ID:      m.requestID,
		Method:  method,
		Params:  params,
	}

	requestBody, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal JSON-RPC request: %w", err)
	}

	m.log.Debug("Making LuCI RPC call", "endpoint", endpoint, "method", method, "requestID", m.requestID)

	// Create HTTP request
	url := fmt.Sprintf("%s/cgi-bin/luci/rpc/%s", m.config.BaseURL, endpoint)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(requestBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	// Add authentication if required
	if useAuth && m.sessionID != "" {
		req.Header.Set("Cookie", fmt.Sprintf("sysauth=%s", m.sessionID))
	}

	// Make the request
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req = req.WithContext(ctx)

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	// Read response
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != 200 {
		if resp.StatusCode == 403 {
			if err := m.authenticate(ctx); err != nil {
				return nil, fmt.Errorf("HTTP request failed with 403 and reauthentication failed")
			}
			// retry it after re-auth - fingers crossed
			m.log.Info("reauthenticated expired session, retrying request")
			return m.makeRPCCall(ctx, endpoint, method, params, useAuth, timeout)
		} else {
			return nil, fmt.Errorf("HTTP request failed with status %d: %s", resp.StatusCode, string(responseBody))
		}
	}

	// Parse JSON-RPC response
	var jsonRpcResponse JsonRpcResponse
	err = json.Unmarshal(responseBody, &jsonRpcResponse)
	if err != nil {
		m.log.Debug("Raw LuCI response", "body", string(responseBody))
		return nil, fmt.Errorf("failed to parse JSON-RPC response: %w", err)
	}
	m.log.Debug("Parsed LuCI response", "payload", jsonRpcResponse)

	// Check for JSON-RPC errors
	if jsonRpcResponse.Error != nil {
		return nil, fmt.Errorf("JSON-RPC error %d: %s",
			jsonRpcResponse.Error.Code,
			jsonRpcResponse.Error.Message)
	}

	return &jsonRpcResponse, nil
}
