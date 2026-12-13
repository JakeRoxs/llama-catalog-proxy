package benchmark

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/correlation"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modeldiagnostics"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/privateorigin"
)

const (
	maxDiagnosticsResponseBytes = 1 << 20
	maxChatResponseBytes        = 1 << 20
	maxChatRequestBytes         = 64 << 10
	maxReadyObservationAge      = 5 * time.Minute

	// contentTypeJSON is the media type used for diagnostics and chat
	// request/response bodies. Centralizing it avoids duplicating the
	// "application/json" literal across header assignments.
	contentTypeJSON = "application/json"
)

type APIClient struct {
	origin              *url.URL
	apiKey              string
	http                *http.Client
	diagnosticInterval  time.Duration
	diagnosticMu        sync.Mutex
	lastDiagnosticQuery time.Time
}

type modelsResponse struct {
	Records         []*modeldiagnostics.ModelSnapshot `json:"models"`
	Cursor          string                            `json:"cursor"`
	GeneratedAt     time.Time                         `json:"generated_at"`
	Coverage        string                            `json:"coverage"`
	ResolvedModelID string                            `json:"resolved_model_id"`
}

type chatMessage struct {
	Role       string      `json:"role"`
	Content    string      `json:"content,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	ToolCalls  []toolCall  `json:"tool_calls,omitempty"`
	Images     []imagePart `json:"-"`
}

type imagePart struct {
	MIMEType string
	Data     []byte
}

// MarshalJSON preserves the OpenAI-compatible string content shape for text
// messages and emits the multimodal content array only when images are present.
func (m chatMessage) MarshalJSON() ([]byte, error) {
	type textMessage struct {
		Role       string     `json:"role"`
		Content    string     `json:"content,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
		ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	}
	if len(m.Images) == 0 {
		return json.Marshal(textMessage{
			Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, ToolCalls: m.ToolCalls,
		})
	}
	type contentPart struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url,omitempty"`
	}
	parts := make([]contentPart, 0, len(m.Images)+1)
	if m.Content != "" {
		parts = append(parts, contentPart{Type: "text", Text: m.Content})
	}
	for _, image := range m.Images {
		parts = append(parts, contentPart{
			Type: "image_url",
			ImageURL: &struct {
				URL string `json:"url"`
			}{URL: "data:" + image.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)},
		})
	}
	return json.Marshal(struct {
		Role       string        `json:"role"`
		Content    []contentPart `json:"content"`
		ToolCallID string        `json:"tool_call_id,omitempty"`
		ToolCalls  []toolCall    `json:"tool_calls,omitempty"`
	}{Role: m.Role, Content: parts, ToolCallID: m.ToolCallID, ToolCalls: m.ToolCalls})
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatChoice struct {
	Message struct {
		Content   string     `json:"content"`
		ToolCalls []toolCall `json:"tool_calls"`
	} `json:"message"`
}

type chatResponse struct {
	Choices []chatChoice `json:"choices"`
}

type requestRecord struct {
	RequestID        string                        `json:"request_id"`
	BackendID        string                        `json:"backend_id"`
	ProxyObservation *correlation.ProxyObservation `json:"proxy_observation"`
}

type chatResult struct {
	Content   string
	ToolCalls []toolCall
	Measure   RequestMeasurement
}

func NewAPIClient(endpoint, apiKey string) (*APIClient, error) {
	origin, err := privateorigin.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("benchmark endpoint: %w", err)
	}
	if apiKey == "" || len(apiKey) > 4096 {
		return nil, errors.New("diagnostics API key is required and must be at most 4096 bytes")
	}
	for _, r := range apiKey {
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("diagnostics API key contains a control character")
		}
	}
	return &APIClient{
		origin:             origin,
		apiKey:             apiKey,
		diagnosticInterval: time.Second,
		http: &http.Client{
			Timeout: 45 * time.Second,
			Transport: &http.Transport{
				ForceAttemptHTTP2:   true,
				TLSHandshakeTimeout: 10 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *APIClient) ObserveReadyModel(ctx context.Context, backend, model string) (*ModelObservation, error) {
	query := url.Values{
		"backend": []string{backend},
		"model":   []string{model},
		"status":  []string{"ready"},
		"limit":   []string{"2"},
	}
	var response modelsResponse
	if err := c.getDiagnostics(ctx, "/diagnostics/v1/models", query, &response); err != nil {
		return nil, err
	}
	if len(response.Records) != 1 || response.Cursor != "" {
		return nil, errors.New("requested model is not uniquely observed ready")
	}
	snapshot := response.Records[0]
	if snapshot == nil || !snapshot.Identity.Valid() ||
		snapshot.Identity.BackendID != backend ||
		(snapshot.Identity.PublicID != model && snapshot.Identity.LocalID != model && response.ResolvedModelID != snapshot.Identity.PublicID) ||
		snapshot.Lifecycle == nil || !snapshot.Lifecycle.Observed ||
		snapshot.Lifecycle.CurrentState != "ready" || snapshot.Lifecycle.ObservedAt == nil ||
		snapshot.Lifecycle.ObservedAt.IsZero() {
		return nil, errors.New("requested model is not uniquely observed ready with a lifecycle timestamp")
	}
	observedAt := *snapshot.Lifecycle.ObservedAt
	age := time.Since(observedAt)
	if age > maxReadyObservationAge || age < -time.Minute {
		return nil, errors.New("requested model readiness evidence is stale or future-dated")
	}
	return &ModelObservation{
		State:       snapshot.Lifecycle.CurrentState,
		ObservedAt:  observedAt,
		Coverage:    response.Coverage,
		Identity:    snapshot.Identity,
		Lifecycle:   snapshot.Lifecycle,
		Provenance:  snapshot.Provenance,
		Activity:    snapshot.Activity,
		GPUWindow:   snapshot.GPUWindow,
		ConfigState: "not_exposed_by_diagnostics_api",
	}, nil
}

func (c *APIClient) RequestObservation(ctx context.Context, requestID, backend string) (*correlation.ProxyObservation, string) {
	if !validRequestID(requestID) {
		return nil, "request_id_unavailable"
	}
	var record requestRecord
	path := "/diagnostics/v1/requests/" + url.PathEscape(requestID)
	if err := c.getDiagnostics(ctx, path, nil, &record); err != nil {
		return nil, diagnosticErrorClass(err)
	}
	if record.RequestID != requestID || record.BackendID != backend || record.ProxyObservation == nil {
		return nil, "observation_unavailable"
	}
	return record.ProxyObservation, "available"
}

func diagnosticErrorClass(err error) string {
	var status *httpStatusError
	if errors.As(err, &status) {
		switch status.status {
		case http.StatusNotFound, http.StatusServiceUnavailable:
			return "history_unavailable"
		case http.StatusUnauthorized:
			return "unauthorized"
		default:
			return "query_failed"
		}
	}
	return "query_failed"
}

type httpStatusError struct {
	status int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("diagnostics API returned HTTP %d", e.status)
}

func (c *APIClient) getDiagnostics(ctx context.Context, path string, query url.Values, dst any) error {
	if err := c.waitDiagnosticSlot(ctx); err != nil {
		return err
	}
	u := *c.origin
	u.Path = path
	u.RawPath = ""
	if query != nil {
		u.RawQuery = query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return errors.New("could not create diagnostics API request")
	}
	request.Header.Set("Accept", contentTypeJSON)
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	response, err := c.http.Do(request)
	if err != nil {
		return errors.New("diagnostics API request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return &httpStatusError{status: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxDiagnosticsResponseBytes+1))
	if err != nil || len(body) > maxDiagnosticsResponseBytes {
		return errors.New("diagnostics API response is unavailable or too large")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return errors.New("diagnostics API returned an invalid response")
	}
	return nil
}

func (c *APIClient) waitDiagnosticSlot(ctx context.Context) error {
	c.diagnosticMu.Lock()
	defer c.diagnosticMu.Unlock()
	if !c.lastDiagnosticQuery.IsZero() {
		wait := c.diagnosticInterval - time.Since(c.lastDiagnosticQuery)
		if wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	c.lastDiagnosticQuery = time.Now()
	return nil
}

// Complete sends one chat-completions request and classifies the outcome. It
// coordinates the request build, transport, and response classification; each
// stage lives in its own helper so the branches remain reviewable.
func (c *APIClient) Complete(ctx context.Context, model string, messages []chatMessage, workload syntheticWorkload, config RequestedConfiguration, maxTokens int, allowTools bool) (chatResult, string) {
	measurement := RequestMeasurement{
		StartedAt:       time.Now(),
		PromptBytes:     promptBytes(messages),
		MaxTokens:       maxTokens,
		DiagnosticState: "pending",
	}
	if allowTools {
		measurement.ToolChoice = config.ToolChoice
	}
	request, body, err := buildChatRequest(ctx, c.origin, chatRequestOptions{
		config: config, model: model, messages: messages, workload: workload, maxTokens: maxTokens, allowTools: allowTools,
	})
	measurement.RequestBytes = len(body)
	if err != nil {
		return failedRequest(&measurement, "request_failed")
	}
	response, err := c.http.Do(request)
	measurement.EndedAt = time.Now()
	if err != nil {
		class := classifyChatTransportError(ctx)
		measurement.ErrorClass = class
		return chatResult{Measure: measurement}, class
	}
	defer response.Body.Close()
	responseStarted := measurement.EndedAt
	measurement.HTTPStatus = response.StatusCode
	if requestID := response.Header.Get("X-Request-ID"); validRequestID(requestID) {
		measurement.RequestID = requestID
	}
	if config.Streaming {
		return readStreamingChat(ctx, config, response, &measurement, responseStarted)
	}
	if messagesContainImages(messages) {
		return readJSONChatResponseLimit(response, &measurement, MaxVisionResponseBytes)
	}
	return readJSONChatResponse(response, &measurement)
}

// buildChatRequest marshals the chat request body, enforces the request size
// limit, and constructs the HTTP request. It returns the marshaled body so the
// caller can record RequestBytes on the success path. Any returned error is a
// "request_failed" condition for the caller.
type chatRequestOptions struct {
	config     RequestedConfiguration
	model      string
	messages   []chatMessage
	workload   syntheticWorkload
	maxTokens  int
	allowTools bool
}

func buildChatRequest(ctx context.Context, origin *url.URL, options chatRequestOptions) (*http.Request, []byte, error) {
	body, err := json.Marshal(chatRequestBody(options.config, options.model, options.messages,
		options.workload, options.maxTokens, options.allowTools))
	limit := chatRequestLimit(options.config)
	if messagesContainImages(options.messages) {
		limit = MaxVisionRequestBytes
	}
	if err != nil || len(body) > limit || !validVisionImages(options.messages) {
		return nil, nil, errors.New("chat request failed or exceeds the size limit")
	}
	u := *origin
	u.Path = "/v1/chat/completions"
	u.RawPath = ""
	u.RawQuery = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, body, err
	}
	if options.config.Streaming {
		request.Header.Set("Accept", "text/event-stream")
	} else {
		request.Header.Set("Accept", contentTypeJSON)
	}
	request.Header.Set("Content-Type", contentTypeJSON)
	return request, body, nil
}

// chatRequestBody assembles the OpenAI-compatible chat-completions payload.
func chatRequestBody(config RequestedConfiguration, model string, messages []chatMessage, workload syntheticWorkload, maxTokens int, allowTools bool) map[string]any {
	requestBody := map[string]any{
		"model":       model,
		"messages":    messages,
		"temperature": config.Temperature,
		"top_p":       config.TopP,
		"max_tokens":  maxTokens,
		"stream":      config.Streaming,
	}
	if workload.ReasoningEffort != "" {
		requestBody["reasoning_effort"] = workload.ReasoningEffort
	}
	if allowTools {
		requestBody["tools"] = []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":        "benchmark_echo",
				"description": "Return the supplied benchmark message unchanged.",
				"parameters": map[string]any{
					"type":                 "object",
					"properties":           map[string]any{"message": map[string]string{"type": "string"}},
					"required":             []string{"message"},
					"additionalProperties": false,
				},
			},
		}}
		if config.ToolChoice != "" {
			requestBody["tool_choice"] = string(config.ToolChoice)
		}
	}
	return requestBody
}

// classifyChatTransportError maps a transport failure of the chat request to
// its stable error class.
func classifyChatTransportError(ctx context.Context) string {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return "request_canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "request_timeout"
	default:
		return "request_failed"
	}
}

// failedRequest stamps a failed request measurement and returns it with the
// given error class.
func failedRequest(measurement *RequestMeasurement, class string) (chatResult, string) {
	measurement.EndedAt = time.Now()
	measurement.ErrorClass = class
	return chatResult{Measure: *measurement}, class
}

// readStreamingChat handles the SSE path of Complete. It reports the
// streaming parse result and its error class.
func readStreamingChat(ctx context.Context, config RequestedConfiguration, response *http.Response, measurement *RequestMeasurement, responseStarted time.Time) (chatResult, string) {
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, maxChatResponseBytes+1))
		measurement.ResponseBytes = len(responseBody)
		measurement.EndedAt = time.Now()
		class := "request_failed"
		if readErr == nil && len(responseBody) > maxChatResponseBytes {
			class = "stream_limit"
		}
		measurement.ErrorClass = class
		return chatResult{Measure: *measurement}, class
	}
	return readStreamingCompletion(ctx, response.Body, measurement.StartedAt, responseStarted, *measurement)
}

// readJSONChatResponse reads and classifies a non-streaming chat response.
func readJSONChatResponse(response *http.Response, measurement *RequestMeasurement) (chatResult, string) {
	return readJSONChatResponseLimit(response, measurement, maxChatResponseBytes)
}

func readJSONChatResponseLimit(response *http.Response, measurement *RequestMeasurement, responseLimit int) (chatResult, string) {
	responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, int64(responseLimit)+1))
	measurement.ResponseBytes = len(responseBody)
	measurement.EndedAt = time.Now()
	if class := chatResponseErrorClassLimit(readErr, len(responseBody), response.StatusCode, responseLimit); class != "" {
		measurement.ErrorClass = class
		return chatResult{Measure: *measurement}, class
	}
	completion, ok := decodeChatCompletion(responseBody)
	if !ok {
		measurement.ErrorClass = "response_invalid"
		return chatResult{Measure: *measurement}, "response_invalid"
	}
	choice := completion.Choices[0]
	measurement.OutputBytes = chatOutputBytes(choice)
	return chatResult{
		Content:   choice.Message.Content,
		ToolCalls: choice.Message.ToolCalls,
		Measure:   *measurement,
	}, ""
}

// chatResponseErrorClass classifies a non-streaming chat response. An empty
// class means the response is usable; the caller parses it.
func chatResponseErrorClass(readErr error, size int, status int) string {
	return chatResponseErrorClassLimit(readErr, size, status, maxChatResponseBytes)
}

func chatResponseErrorClassLimit(readErr error, size int, status int, responseLimit int) string {
	if readErr != nil {
		return "request_failed"
	}
	if size > responseLimit {
		if status >= 200 && status < 300 {
			return "response_invalid"
		}
		return "request_failed"
	}
	if status < 200 || status >= 300 {
		return "request_failed"
	}
	return ""
}

// decodeChatCompletion parses a chat-completions response body and reports
// whether it contains at least one choice.
func decodeChatCompletion(body []byte) (chatResponse, bool) {
	var completion chatResponse
	if err := json.Unmarshal(body, &completion); err != nil || len(completion.Choices) == 0 {
		return chatResponse{}, false
	}
	return completion, true
}

// chatOutputBytes counts the measured output bytes of a chat choice: its
// content plus every tool call's serialized arguments.
func chatOutputBytes(choice chatChoice) int {
	outputBytes := len(choice.Message.Content)
	for _, call := range choice.Message.ToolCalls {
		outputBytes += len(call.Function.Arguments)
	}
	return outputBytes
}

func (c *APIClient) attachObservation(ctx context.Context, measurement *RequestMeasurement, backend string) {
	observation, state := c.RequestObservation(ctx, measurement.RequestID, backend)
	measurement.ProxyObservation = observation
	measurement.DiagnosticState = state
}

// chatRequestLimit returns the maximum serialized chat request size for the
// run's configuration. Retrieval mode may raise the standard 64 KiB cap up to
// MaxRetrievalRequestBytes via an explicitly validated ceiling; a ceiling of
// zero keeps the standard cap.
func chatRequestLimit(config RequestedConfiguration) int {
	if config.Retrieval != nil && config.Retrieval.MaxRequestBytes > 0 {
		return config.Retrieval.MaxRequestBytes
	}
	return maxChatRequestBytes
}

func messagesContainImages(messages []chatMessage) bool {
	for _, message := range messages {
		if len(message.Images) > 0 {
			return true
		}
	}
	return false
}

func validVisionImages(messages []chatMessage) bool {
	for _, message := range messages {
		for _, image := range message.Images {
			if image.MIMEType != "image/png" || len(image.Data) == 0 ||
				len(image.Data) > MaxVisionImageBytes {
				return false
			}
		}
	}
	return true
}

func promptBytes(messages []chatMessage) int {
	total := 0
	for _, message := range messages {
		total += len(message.Content)
		for _, image := range message.Images {
			total += len(image.Data)
		}
		for _, call := range message.ToolCalls {
			total += len(call.Function.Arguments)
		}
	}
	return total
}

func toolMessage(call toolCall, expected string) (string, bool) {
	if call.Type != "function" || call.Function.Name != "benchmark_echo" ||
		call.ID == "" || len(call.ID) > 128 || strings.ContainsAny(call.ID, "\r\n\x00") ||
		len(call.Function.Arguments) > 1024 {
		return "", false
	}
	var args struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil ||
		!utf8.ValidString(args.Message) || args.Message != expected {
		return "", false
	}
	return args.Message, true
}
