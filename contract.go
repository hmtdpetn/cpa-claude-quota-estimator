package main

import (
	"encoding/json"
	"net/http"
	"time"
)

// Wire contract for the CLIProxyAPI native plugin RPC (ABI version 1).
// Method names and JSON shapes were checked against CLIProxyAPI v7.3.11:
// sdk/pluginabi/types.go, sdk/pluginapi/types.go, internal/pluginhost/rpc_schema.go.

const (
	pluginID      = "cpa-claude-quota-estimator"
	pluginName    = "CPA Claude Quota Estimator"
	pluginVersion = "0.2.0"

	abiVersion uint32 = 1
	// schemaVersion 6 keeps management JSON responses unescaped. Nothing in
	// schema 2..5 changes usage.handle or management.handle for this plugin.
	schemaVersion uint32 = 6
)

const (
	methodPluginRegister     = "plugin.register"
	methodPluginReconfigure  = "plugin.reconfigure"
	methodPluginShutdown     = "plugin.shutdown"
	methodManagementRegister = "management.register"
	methodManagementHandle   = "management.handle"
	methodUsageHandle        = "usage.handle"

	methodHostHTTPDo   = "host.http.do"
	methodHostLog      = "host.log"
	methodHostAuthList = "host.auth.list"
	methodHostAuthGet  = "host.auth.get"
)

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type registration struct {
	SchemaVersion uint32       `json:"schema_version"`
	Metadata      metadata     `json:"metadata"`
	Capabilities  capabilities `json:"capabilities"`
}

// metadata mirrors pluginapi.Metadata, which has no JSON tags.
type metadata struct {
	Name             string
	Version          string
	Author           string
	GitHubRepository string
	ConfigFields     []configField
}

type configField struct {
	Name        string
	Type        string
	EnumValues  []string `json:",omitempty"`
	Description string
}

// capabilities lists every flag explicitly so the registration is auditable:
// only usage_plugin and management_api are true.
type capabilities struct {
	ModelRegistrar            bool `json:"model_registrar"`
	ModelProvider             bool `json:"model_provider"`
	AuthProvider              bool `json:"auth_provider"`
	FrontendAuthProvider      bool `json:"frontend_auth_provider"`
	Scheduler                 bool `json:"scheduler"`
	ModelRouter               bool `json:"model_router"`
	Executor                  bool `json:"executor"`
	RequestTranslator         bool `json:"request_translator"`
	RequestNormalizer         bool `json:"request_normalizer"`
	RequestInterceptor        bool `json:"request_interceptor"`
	RequestLifecyclePlugin    bool `json:"request_lifecycle_plugin"`
	ResponseTranslator        bool `json:"response_translator"`
	ResponseBeforeTranslator  bool `json:"response_before_translator"`
	ResponseAfterTranslator   bool `json:"response_after_translator"`
	ResponseInterceptor       bool `json:"response_interceptor"`
	StreamChunkInterceptor    bool `json:"response_stream_interceptor"`
	WebSocketResponseObserver bool `json:"websocket_response_observer"`
	ThinkingApplier           bool `json:"thinking_applier"`
	UsagePlugin               bool `json:"usage_plugin"`
	CommandLinePlugin         bool `json:"command_line_plugin"`
	ManagementAPI             bool `json:"management_api"`
	QuotaProvider             bool `json:"quota_provider"`
}

type managementRoute struct {
	Method      string
	Path        string
	Description string
}

type resourceRoute struct {
	Path        string
	Menu        string
	Description string
}

type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

// managementRequest mirrors pluginapi.ManagementRequest (no JSON tags).
type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   map[string][]string
	Body    []byte
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

// usageRecord mirrors pluginapi.UsageRecord (no JSON tags, so Go field names
// are the wire names). Fields that could carry secrets or content (APIKey,
// Failure.Body) are decoded only because they share the struct; they are never
// stored or logged.
type usageRecord struct {
	Provider        string
	ExecutorType    string
	Model           string
	Alias           string
	APIKey          string
	SessionID       string
	AuthID          string
	AuthIndex       string
	AuthType        string
	ResponseModel   string
	Stream          bool
	RequestedAt     time.Time
	Latency         time.Duration
	Failed          bool
	Failure         usageFailure
	Detail          usageDetail
	ResponseHeaders http.Header
}

type usageFailure struct {
	StatusCode int
	Body       string
}

// usageDetail uses Anthropic semantics for Claude: InputTokens excludes cache
// reads and cache writes, and OutputTokens already includes thinking tokens.
type usageDetail struct {
	InputTokens         int64
	OutputTokens        int64
	ReasoningTokens     int64
	CachedTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	TotalTokens         int64
}

type hostAuthFileEntry struct {
	ID          string    `json:"id,omitempty"`
	AuthIndex   string    `json:"auth_index,omitempty"`
	Name        string    `json:"name"`
	Type        string    `json:"type,omitempty"`
	Provider    string    `json:"provider,omitempty"`
	Label       string    `json:"label,omitempty"`
	Status      string    `json:"status,omitempty"`
	Disabled    bool      `json:"disabled,omitempty"`
	Unavailable bool      `json:"unavailable,omitempty"`
	Email       string    `json:"email,omitempty"`
	AccountType string    `json:"account_type,omitempty"`
	Account     string    `json:"account,omitempty"`
	Note        string    `json:"note,omitempty"`
	LastRefresh time.Time `json:"last_refresh,omitempty"`
}

type hostAuthListResponse struct {
	Files []hostAuthFileEntry `json:"files"`
}

type hostAuthGetRequest struct {
	AuthIndex string `json:"auth_index"`
}

type hostAuthGetResponse struct {
	AuthIndex string          `json:"auth_index"`
	JSON      json.RawMessage `json:"json"`
}

type hostHTTPRequest struct {
	Method  string              `json:"method"`
	URL     string              `json:"url"`
	Headers map[string][]string `json:"headers,omitempty"`
	Body    []byte              `json:"body,omitempty"`
}

// hostHTTPResponse mirrors pluginapi.HTTPResponse (no JSON tags).
type hostHTTPResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type hostLogRequest struct {
	Level   string         `json:"level"`
	Message string         `json:"message"`
	Fields  map[string]any `json:"fields,omitempty"`
}

func okEnvelope(value any) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		return errorEnvelope("marshal_failed", "failed to encode result")
	}
	out, err := json.Marshal(envelope{OK: true, Result: raw})
	if err != nil {
		return errorEnvelope("marshal_failed", "failed to encode envelope")
	}
	return out
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

var emptyOK = []byte(`{"ok":true,"result":{}}`)
