package routerman

import "slices"

// ConnectResult represents the result of a WiFi connection attempt
type ConnectResult struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

// JsonRpcRequest represents a JSON-RPC request structure
type JsonRpcRequest struct {
	JsonRpc string      `json:"jsonrpc"`
	ID      int         `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

// JsonRpcResponse represents a JSON-RPC response structure
type JsonRpcResponse struct {
	JsonRpc string        `json:"jsonrpc"`
	ID      int           `json:"id"`
	Result  string        `json:"result,omitempty"`
	Error   *JsonRpcError `json:"error,omitempty"`
}

// JsonRpcError represents a JSON-RPC error
type JsonRpcError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// WiFiScanResponse represents the top-level response from a WiFi scan
type WiFiScanResponse struct {
	Results []WiFiScanResult `json:"results"`
}

// WiFiScanResult represents a single WiFi network scan result
type WiFiScanResult struct {
	SSID         string         `json:"ssid,omitempty"`
	BSSID        string         `json:"bssid"`
	Mode         string         `json:"mode"`
	Band         int            `json:"band"`
	Channel      int            `json:"channel"`
	MHz          int            `json:"mhz"`
	Signal       int            `json:"signal"`
	Quality      int            `json:"quality"`
	QualityMax   int            `json:"quality_max"`
	HTOperation  *HTOperation   `json:"ht_operation,omitempty"`
	VHTOperation *VHTOperation  `json:"vht_operation,omitempty"`
	Encryption   EncryptionInfo `json:"encryption"`
}

// HTOperation represents 802.11n HT (High Throughput) operation parameters
type HTOperation struct {
	PrimaryChannel         int    `json:"primary_channel"`
	SecondaryChannelOffset string `json:"secondary_channel_offset"`
	ChannelWidth           int    `json:"channel_width"`
}

// VHTOperation represents 802.11ac VHT (Very High Throughput) operation parameters
type VHTOperation struct {
	ChannelWidth int `json:"channel_width"`
	CenterFreq1  int `json:"center_freq_1"`
	CenterFreq2  int `json:"center_freq_2"`
}

// EncryptionInfo represents the encryption/security settings of a WiFi network
type EncryptionInfo struct {
	Enabled        bool     `json:"enabled"`
	WPA            []int    `json:"wpa,omitempty"`
	Authentication []string `json:"authentication,omitempty"`
	Ciphers        []string `json:"ciphers,omitempty"`
}
type UCISecurityConfig struct {
	Encryption string `json:"encryption"`
	IEEE80211W string `json:"ieee80211w"` // "0" (disabled), "1" (optional), "2" (required), or "" (default)
}

func (e EncryptionInfo) ToUCIConfig() UCISecurityConfig {
	if !e.Enabled {
		return UCISecurityConfig{Encryption: "none"}
	}

	hasAuth := func(target string) bool {
		return slices.Contains(e.Authentication, target)
	}
	hasWPA := func(ver int) bool {
		return slices.Contains(e.WPA, ver)
	}

	if hasAuth("owe") {
		return UCISecurityConfig{
			Encryption: "owe",
			IEEE80211W: "2",
		}
	}

	var base string
	var mfp string

	switch {
	case hasAuth("sae") && hasAuth("psk"):
		// Transition-mode AP: connect via psk2 with optional MFP for reliable STA association
		base = "psk2"
		mfp = "1"

	case hasAuth("sae"):
		return UCISecurityConfig{
			Encryption: "sae",
			IEEE80211W: "2",
		}

	case hasAuth("psk"):
		if hasWPA(1) && hasWPA(2) {
			base = "psk-mixed"
		} else if hasWPA(2) {
			base = "psk2"
		} else if hasWPA(1) {
			base = "psk"
		}

	case hasAuth("802.1x") || hasAuth("eap"):
		if hasWPA(2) && hasWPA(3) {
			base = "wpa2"
			mfp = "1"
		} else if hasWPA(3) {
			return UCISecurityConfig{
				Encryption: "wpa3",
				IEEE80211W: "2",
			}
		} else if hasWPA(1) && hasWPA(2) {
			base = "wpa-mixed"
		} else if hasWPA(2) {
			base = "wpa2"
		} else if hasWPA(1) {
			base = "wpa"
		}

	default:
		return UCISecurityConfig{Encryption: "wep+open"}
	}

	// Append cipher overrides for WPA/WPA2 modes
	hasTKIP := slices.Contains(e.Ciphers, "tkip")
	hasCCMP := slices.Contains(e.Ciphers, "ccmp")

	switch {
	case hasTKIP && hasCCMP:
		base += "+tkip+ccmp"
	case hasTKIP:
		base += "+tkip"
	}

	return UCISecurityConfig{
		Encryption: base,
		IEEE80211W: mfp,
	}
}
