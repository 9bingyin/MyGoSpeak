package storage

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
)

const (
	LanguageSystem = "system"

	UpdateStable  = "stable"
	UpdatePreview = "preview"

	ThemeModeSystem = "system"
	ThemeModeDark   = "dark"
	ThemeModeLight  = "light"

	NoiseRNNoise        = "rnnoise"
	NoiseDeepFilterNet3 = "deepfilternet3"
	NoiseWebRTC         = "webrtc"
	NoiseOff            = "off"

	MaxSoundVolume    = 150
	MuteGainDB        = -61
	MaxGainDB         = 20
	DefaultTargetLUFS = -18
	MinTargetLUFS     = -30
	MaxTargetLUFS     = -12

	TransmitVAD        = "vad"
	TransmitPTT        = "ptt"
	TransmitContinuous = "continuous"

	CodecH264 = "h264"
	CodecH265 = "h265"
	CodecAV1  = "av1"

	ProxyModeSystem = "system"
	ProxyModeManual = "manual"
	ProxyModeOff    = "off"

	ProxySchemeHTTP   = "http"
	ProxySchemeHTTPS  = "https"
	ProxySchemeSOCKS5 = "socks5"

	ProxyCredentialID = "network-proxy-password"

	DefaultMemoryLimitMB = 512
	MinMemoryLimitMB     = 128
	MaxMemoryLimitMB     = 2048
)

var (
	ErrConfigNotLoaded = errors.New("config was not loaded")
)

// Config holds declarative user configuration stored in $XDG_CONFIG_HOME/mygospeak/config.json.
// It is intentionally separated from mutable runtime state so it can be managed as a read-only
// NixOS / Home Manager symlink without conflicting with runtime UI updates.
type Config struct {
	Language      string             `json:"language"`
	UpdateChannel string             `json:"update_channel"`
	Privacy       PrivacyConfig      `json:"privacy"`
	Appearance    AppearanceConfig   `json:"appearance"`
	Audio         AudioConfig        `json:"audio"`
	Transmission  TransmissionConfig `json:"transmission"`
	Sounds        SoundsConfig       `json:"sounds"`
	Live          LiveConfig         `json:"live"`
	Proxy         ProxyConfig        `json:"proxy"`
	Memory        MemoryConfig       `json:"memory"`
}

type ProxyConfig struct {
	Mode         string   `json:"mode,omitempty"`
	Scheme       string   `json:"scheme,omitempty"`
	Host         string   `json:"host,omitempty"`
	Port         int      `json:"port,omitempty"`
	Username     string   `json:"username,omitempty"`
	CredentialID string   `json:"credential_id,omitempty"`
	Bypass       []string `json:"bypass,omitempty"`
}

type MemoryConfig struct {
	LimitEnabled bool `json:"limit_enabled,omitempty"`
	LimitMB      int  `json:"limit_mb,omitempty"`
}

type PrivacyConfig struct {
	ShareClientInfo bool `json:"share_client_info"`
}

type AppearanceConfig struct {
	Mode        string `json:"mode"`
	LightTheme  string `json:"light_theme,omitempty"`
	DarkTheme   string `json:"dark_theme,omitempty"`
	Accent      string `json:"accent,omitempty"`
	LiquidGlass bool   `json:"liquid_glass"`
}

type AudioConfig struct {
	InputDevice      string  `json:"input_device,omitempty"`
	OutputDevice     string  `json:"output_device,omitempty"`
	InputGainDB      float64 `json:"input_gain_db"`
	OutputGainDB     float64 `json:"output_gain_db"`
	NoiseSuppression string  `json:"noise_suppression"`
	MicLeveling      bool    `json:"mic_leveling"`
	EchoCancellation bool    `json:"echo_cancellation"`
	AutoLeveling     bool    `json:"auto_leveling"`
	TargetLUFS       float64 `json:"target_lufs"`
	AppAudioVolume   float64 `json:"app_audio_volume"`
}

type TransmissionConfig struct {
	Mode      string `json:"mode"`
	ReleaseMS int    `json:"release_ms"`
	Platform  string `json:"platform,omitempty"`
	KeyCode   uint32 `json:"key_code,omitempty"`
	Modifiers uint8  `json:"modifiers,omitempty"`
	KeyName   string `json:"key_name,omitempty"`
}

type SoundsConfig struct {
	Grouped             bool     `json:"grouped,omitempty"`
	WhileMuted          bool     `json:"whileMuted,omitempty"`
	WhileAway           bool     `json:"whileAway,omitempty"`
	DesktopAlerts       bool     `json:"desktopAlerts,omitempty"`
	HidePokeAlerts      bool     `json:"hidePokeAlerts,omitempty"`
	HideStreamAlerts    bool     `json:"hideStreamAlerts,omitempty"`
	HideRecordingAlerts bool     `json:"hideRecordingAlerts,omitempty"`
	Volume              float64  `json:"volume"`
	Disabled            []string `json:"disabled,omitempty"`
	Spoken              []string `json:"spoken,omitempty"`
}

type CodecBackend struct {
	Encoder string `json:"encoder,omitempty"`
	Decoder string `json:"decoder,omitempty"`
}

type LiveBackends struct {
	H264 CodecBackend `json:"h264"`
	H265 CodecBackend `json:"h265"`
	AV1  CodecBackend `json:"av1"`
	VP8  CodecBackend `json:"vp8,omitzero"`
	VP9  CodecBackend `json:"vp9,omitzero"`
}

type LiveConfig struct {
	Codec            string       `json:"codec"`
	Height           int          `json:"height"`
	FPS              int          `json:"fps"`
	BitrateKbps      int          `json:"bitrate_kbps"`
	AudioBitrateKbps int          `json:"audio_bitrate_kbps"`
	ViewerLimit      int          `json:"viewer_limit"`
	SoftwareOnly     bool         `json:"software_only"`
	StreamStats      bool         `json:"stream_stats,omitempty"`
	Backends         LiveBackends `json:"backends"`
}

func DefaultAudioConfig() AudioConfig {
	return AudioConfig{
		NoiseSuppression: NoiseRNNoise,
		EchoCancellation: true,
		AutoLeveling:     true,
		TargetLUFS:       DefaultTargetLUFS,
		AppAudioVolume:   50,
	}
}

func DefaultLiveConfig() LiveConfig {
	return LiveConfig{
		Codec:            CodecH264,
		Height:           1080,
		FPS:              30,
		BitrateKbps:      3000,
		AudioBitrateKbps: 128,
	}
}

func DefaultProxyConfig() ProxyConfig {
	return ProxyConfig{
		Mode:   ProxyModeSystem,
		Scheme: ProxySchemeHTTP,
	}
}

func DefaultProxyBypass() []string {
	return []string{"localhost", "127.0.0.1", "::1"}
}

func ParseBypassList(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for part := range strings.FieldsFuncSeq(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	}) {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		key := strings.ToLower(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
	}
	return out
}

func FormatBypassList(items []string) string {
	return strings.Join(items, ", ")
}

func (p ProxyConfig) Clone() ProxyConfig {
	p.Bypass = slices.Clone(p.Bypass)
	return p
}

func (p ProxyConfig) Equal(other ProxyConfig) bool {
	return p.Mode == other.Mode &&
		p.Scheme == other.Scheme &&
		p.Host == other.Host &&
		p.Port == other.Port &&
		p.Username == other.Username &&
		p.CredentialID == other.CredentialID &&
		slices.Equal(p.Bypass, other.Bypass)
}

func (p ProxyConfig) Normalized() ProxyConfig {
	switch strings.ToLower(strings.TrimSpace(p.Mode)) {
	case ProxyModeManual:
		p.Mode = ProxyModeManual
	case ProxyModeOff:
		p.Mode = ProxyModeOff
	default:
		p.Mode = ProxyModeSystem
	}
	switch strings.ToLower(strings.TrimSpace(p.Scheme)) {
	case ProxySchemeHTTPS:
		p.Scheme = ProxySchemeHTTPS
	case ProxySchemeSOCKS5:
		p.Scheme = ProxySchemeSOCKS5
	default:
		p.Scheme = ProxySchemeHTTP
	}
	p.Host = strings.TrimSpace(p.Host)
	p.Username = strings.TrimSpace(p.Username)
	if p.CredentialID != ProxyCredentialID {
		p.CredentialID = ""
	}
	p.Bypass = ParseBypassList(strings.Join(p.Bypass, ","))
	return p
}

func (p ProxyConfig) Validate() error {
	p = p.Normalized()
	if p.Mode != ProxyModeManual {
		return nil
	}
	if p.Host == "" || strings.ContainsAny(p.Host, " \t\r\n/@\\?") || strings.Contains(p.Host, "://") {
		return errors.New("invalid proxy host")
	}
	if p.Port < 1 || p.Port > 65535 {
		return errors.New("invalid proxy port")
	}
	if strings.ContainsAny(p.Username, "\r\n") {
		return errors.New("invalid proxy username")
	}
	for _, entry := range p.Bypass {
		if strings.ContainsAny(entry, " \t\r\n") {
			return errors.New("invalid proxy bypass entry")
		}
	}
	return nil
}

func DefaultMemoryConfig() MemoryConfig {
	return MemoryConfig{
		LimitEnabled: false,
		LimitMB:      DefaultMemoryLimitMB,
	}
}

func (m MemoryConfig) Normalized() MemoryConfig {
	if m.LimitMB <= 0 {
		m.LimitMB = DefaultMemoryLimitMB
	}
	m.LimitMB = max(MinMemoryLimitMB, min(MaxMemoryLimitMB, m.LimitMB))
	return m
}

func DefaultConfig() Config {
	return Config{
		Language:      LanguageSystem,
		UpdateChannel: UpdateStable,
		Appearance: AppearanceConfig{
			Mode: ThemeModeSystem,
		},
		Audio:        DefaultAudioConfig(),
		Transmission: TransmissionConfig{Mode: TransmitVAD, ReleaseMS: 200},
		Sounds: SoundsConfig{
			Volume: 100,
		},
		Live:   DefaultLiveConfig(),
		Proxy:  DefaultProxyConfig(),
		Memory: DefaultMemoryConfig(),
	}
}

// LinearGain converts a dB gain setting (MuteGainDB..MaxGainDB) to a linear multiplier.
func LinearGain(db float64) float64 {
	if math.IsNaN(db) || math.IsInf(db, 0) {
		return 1
	}
	if db <= MuteGainDB {
		return 0
	}
	return math.Pow(10, min(MaxGainDB, db)/20.0)
}

func (a AudioConfig) InputLinearGain() float64 {
	return LinearGain(a.InputGainDB)
}

func (a AudioConfig) OutputLinearGain() float64 {
	return LinearGain(a.OutputGainDB)
}

func (a AudioConfig) AppAudioLinearGain() float64 {
	if math.IsNaN(a.AppAudioVolume) || math.IsInf(a.AppAudioVolume, 0) {
		return 0.5
	}
	return max(0, min(1, a.AppAudioVolume/100.0))
}

func (a AudioConfig) Normalized() AudioConfig {
	clamp := func(v, lo, hi, fallback float64) float64 {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fallback
		}
		return max(lo, min(hi, v))
	}
	a.InputGainDB = clamp(a.InputGainDB, MuteGainDB, MaxGainDB, 0)
	a.OutputGainDB = clamp(a.OutputGainDB, MuteGainDB, MaxGainDB, 0)
	a.AppAudioVolume = clamp(a.AppAudioVolume, 0, 100, DefaultAudioConfig().AppAudioVolume)
	switch strings.ToLower(strings.TrimSpace(a.NoiseSuppression)) {
	case NoiseRNNoise:
		a.NoiseSuppression = NoiseRNNoise
	case NoiseDeepFilterNet3:
		a.NoiseSuppression = NoiseDeepFilterNet3
	case NoiseWebRTC:
		a.NoiseSuppression = NoiseWebRTC
	case NoiseOff:
		a.NoiseSuppression = NoiseOff
	default:
		a.NoiseSuppression = NoiseRNNoise
	}
	if !(a.TargetLUFS >= MinTargetLUFS && a.TargetLUFS <= MaxTargetLUFS) {
		a.TargetLUFS = DefaultTargetLUFS
	}
	return a
}

func (c Config) Normalized() Config {
	if c.UpdateChannel != UpdatePreview {
		c.UpdateChannel = UpdateStable
	}
	c.Language = strings.TrimSpace(c.Language)
	if c.Language == "" {
		c.Language = LanguageSystem
	}
	switch strings.ToLower(strings.TrimSpace(c.Appearance.Mode)) {
	case ThemeModeDark:
		c.Appearance.Mode = ThemeModeDark
	case ThemeModeLight:
		c.Appearance.Mode = ThemeModeLight
	default:
		c.Appearance.Mode = ThemeModeSystem
	}
	c.Appearance.LightTheme = strings.ToLower(strings.TrimSpace(c.Appearance.LightTheme))
	c.Appearance.DarkTheme = strings.ToLower(strings.TrimSpace(c.Appearance.DarkTheme))
	c.Appearance.Accent = strings.ToLower(strings.TrimSpace(c.Appearance.Accent))
	c.Audio = c.Audio.Normalized()
	switch c.Transmission.Mode {
	case "", TransmitVAD:
		c.Transmission.Mode = TransmitVAD
	case TransmitPTT, TransmitContinuous:
	default:
		c.Transmission.Mode = TransmitPTT
	}
	c.Transmission.ReleaseMS = max(0, min(1000, c.Transmission.ReleaseMS))
	if math.IsNaN(c.Sounds.Volume) || math.IsInf(c.Sounds.Volume, 0) {
		c.Sounds.Volume = 100
	} else {
		c.Sounds.Volume = max(0, min(MaxSoundVolume, c.Sounds.Volume))
	}
	c.Sounds.Disabled = slices.Clone(c.Sounds.Disabled)
	slices.Sort(c.Sounds.Disabled)
	c.Sounds.Disabled = slices.Compact(c.Sounds.Disabled)
	c.Sounds.Spoken = slices.Clone(c.Sounds.Spoken)
	slices.Sort(c.Sounds.Spoken)
	c.Sounds.Spoken = slices.Compact(c.Sounds.Spoken)
	switch strings.ToLower(strings.TrimSpace(c.Live.Codec)) {
	case CodecH265:
		c.Live.Codec = CodecH265
	case CodecAV1:
		c.Live.Codec = CodecAV1
	default:
		c.Live.Codec = CodecH264
	}
	c.Proxy = c.Proxy.Normalized()
	c.Memory = c.Memory.Normalized()
	return c
}

// ConfigStore reads and writes config.json. When the file is a symlink or
// read-only (e.g. managed declaratively by NixOS / Home Manager), Save becomes
// a no-op so runtime tweaks never clobber the managed symlink.
type ConfigStore struct {
	mu       sync.Mutex
	path     string
	loaded   bool
	readOnly bool
}

func NewConfigStore(path string) *ConfigStore {
	return &ConfigStore{path: path}
}

func (s *ConfigStore) ReadOnly() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readOnly
}

func (s *ConfigStore) Load() (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	defaults := DefaultConfig()
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.loaded = true
		s.readOnly = false
		return defaults, nil
	}
	if err != nil {
		s.loaded = false
		return defaults, err
	}
	cfg := defaults
	if err := json.Unmarshal(data, &cfg); err != nil {
		s.loaded = false
		return defaults, err
	}
	s.loaded = true
	s.readOnly = isReadOnlyPath(s.path)
	return cfg.Normalized(), nil
}

func (s *ConfigStore) Save(cfg Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return ErrConfigNotLoaded
	}
	if s.readOnly || isReadOnlyPath(s.path) {
		s.readOnly = true
		return nil
	}
	data, err := json.MarshalIndent(cfg.Normalized(), "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(data, '\n'))
}

func isReadOnlyPath(path string) bool {
	linfo, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if linfo.Mode().Perm()&0o200 == 0 {
		return true
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return true
	}
	_ = f.Close()
	return false
}
