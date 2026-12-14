package benchmark

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStreamingCompletionSeparatesReasoningAndAnswer(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"thinking"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	result, class := parseTestStream(t, body)
	if class != "" || result.Content != "answer" {
		t.Fatalf("stream result = %+v, class=%q", result, class)
	}
	if result.Measure.FirstOutputMS == nil || result.Measure.FirstReasoningMS == nil ||
		result.Measure.FirstAnswerMS == nil || result.Measure.StreamEndMS == nil ||
		result.Measure.FinishReason != "stop" {
		t.Fatalf("missing first-output/final-answer timing: %+v", result.Measure)
	}
	if result.Measure.OutputBytes != len("answer") {
		t.Fatalf("output bytes = %d", result.Measure.OutputBytes)
	}
}

func TestStreamingCompletionBuildsToolCallDeltas(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"benchmark_echo","arguments":"{\"message\":"}}]}}]}`,
		``,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"TOOL_ROUND_TRIP_OK\"}"}}]},"finish_reason":"tool_calls"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	result, class := parseTestStream(t, body)
	if class != "" || len(result.ToolCalls) != 1 {
		t.Fatalf("stream tool result = %+v, class=%q", result, class)
	}
	if message, ok := toolMessage(result.ToolCalls[0], "TOOL_ROUND_TRIP_OK"); !ok || message != "TOOL_ROUND_TRIP_OK" {
		t.Fatalf("streamed tool arguments invalid: %+v", result.ToolCalls[0])
	}
}

func TestStreamingCompletionCapturesUsageAndDraftTimings(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":1},"timings":{"draft_n":4,"draft_n_accepted":2}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	result, class := parseTestStream(t, body)
	if class != "" {
		t.Fatalf("stream class=%q", class)
	}
	if result.Measure.StreamPromptTokens == nil || *result.Measure.StreamPromptTokens != 12 ||
		result.Measure.StreamCompletionTokens == nil || *result.Measure.StreamCompletionTokens != 1 ||
		result.Measure.DraftTokens == nil || *result.Measure.DraftTokens != 4 ||
		result.Measure.DraftAccepted == nil || *result.Measure.DraftAccepted != 2 {
		t.Fatalf("stream metadata not captured: %+v", result.Measure)
	}
}

func TestStreamingCompletionClassifiesErrorsAndMalformedEvents(t *testing.T) {
	tests := map[string]struct {
		body  string
		class string
	}{
		"error event":    {`data: {"error":{"message":"private response text"}}` + "\n\n", "stream_error"},
		"malformed json": {"data: {not-json}\n\n", "response_invalid"},
		"missing finish": {`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n", "stream_incomplete"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			result, class := parseTestStream(t, test.body)
			if class != test.class || result.Measure.ErrorClass != test.class {
				t.Fatalf("class=%q measurement=%q, want %q", class, result.Measure.ErrorClass, test.class)
			}
		})
	}
}

func TestStreamingCompletionEnforcesResponseAndEventBounds(t *testing.T) {
	t.Run("response bytes", func(t *testing.T) {
		result, class := parseTestStream(t, strings.Repeat("x", maxChatResponseBytes+1))
		if class != "stream_limit" || result.Measure.ErrorClass != class {
			t.Fatalf("class=%q measure=%+v", class, result.Measure)
		}
	})
	t.Run("event bytes", func(t *testing.T) {
		result, class := parseTestStream(t, "data: "+strings.Repeat("x", maxStreamEventBytes)+"\n\n")
		if class != "stream_limit" || result.Measure.ErrorClass != class {
			t.Fatalf("class=%q measure=%+v", class, result.Measure)
		}
	})
	t.Run("event count", func(t *testing.T) {
		event := "data: {}\n\n"
		result, class := parseTestStream(t, strings.Repeat(event, maxStreamEvents+1))
		if class != "stream_limit" || result.Measure.ErrorClass != class {
			t.Fatalf("class=%q measure=%+v", class, result.Measure)
		}
	})
}

func TestStreamingCompletionHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	result, class := readStreamingCompletion(ctx, strings.NewReader(""), started, started, RequestMeasurement{})
	if class != "request_canceled" || result.Measure.ErrorClass != class {
		t.Fatalf("class=%q measure=%+v", class, result.Measure)
	}
}

func TestStreamingCompletionClassifiesCancellationDuringRead(t *testing.T) {
	tests := []struct {
		name   string
		cancel bool
		err    error
		want   string
	}{
		{"canceled transport read", true, io.ErrUnexpectedEOF, "request_canceled"},
		{"canceled EOF", true, io.EOF, "request_canceled"},
		{"live transport error", false, io.ErrUnexpectedEOF, "stream_failed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := streamReadError{err: tc.err}
			if tc.cancel {
				body.cancel = cancel
			}
			started := time.Now()
			result, class := readStreamingCompletion(ctx, body, started, started, RequestMeasurement{})
			if class != tc.want || result.Measure.ErrorClass != tc.want {
				t.Fatalf("class=%q measurement=%q, want %q", class, result.Measure.ErrorClass, tc.want)
			}
		})
	}
}

type streamReadError struct {
	err    error
	cancel context.CancelFunc
}

func (r streamReadError) Read([]byte) (int, error) {
	if r.cancel != nil {
		r.cancel()
	}
	return 0, r.err
}

func TestCompleteUsesSSEOnlyWhenStreamingRequested(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Stream {
			t.Errorf("stream request body = %+v, err=%v", body, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-ID", "req-123")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	config := RequestedConfiguration{Temperature: 0, TopP: 1, Streaming: true}
	result, class := client.Complete(context.Background(), "m", []chatMessage{{Role: "user", Content: "hello"}}, syntheticWorkload{}, config, 4, false)
	if class != "" || result.Content != "ok" || result.Measure.RequestID != "req-123" ||
		result.Measure.ResponseStartMS == nil || result.Measure.FirstAnswerMS == nil {
		t.Fatalf("stream completion = %+v, class=%q", result, class)
	}
}

func TestStreamingHTTP200PreservesInStreamErrorClassWithoutBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"private model output\"}}\n\n"))
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	config := RequestedConfiguration{Temperature: 0, TopP: 1, Streaming: true}
	result, class := client.Complete(context.Background(), "m", []chatMessage{{Role: "user", Content: "hello"}}, syntheticWorkload{}, config, 4, false)
	if class != "stream_error" || result.Measure.HTTPStatus != http.StatusOK ||
		result.Content != "" || strings.Contains(result.Measure.ErrorClass, "private") {
		t.Fatalf("stream error result=%+v class=%q", result, class)
	}
}

func TestStreamingCompletionStopsWhenRequestContextIsCanceled(t *testing.T) {
	wroteEvent := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		close(wroteEvent)
		<-r.Context().Done()
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct {
		result chatResult
		class  string
	}, 1)
	go func() {
		result, class := client.Complete(ctx, "m", []chatMessage{{Role: "user", Content: "hello"}},
			syntheticWorkload{}, RequestedConfiguration{Temperature: 0, TopP: 1, Streaming: true}, 4, false)
		done <- struct {
			result chatResult
			class  string
		}{result: result, class: class}
	}()
	<-wroteEvent
	cancel()
	outcome := <-done
	if outcome.class != "request_canceled" || outcome.result.Measure.ErrorClass != "request_canceled" {
		t.Fatalf("canceled stream = %+v, class=%q", outcome.result, outcome.class)
	}
}

func parseTestStream(t *testing.T, body string) (chatResult, string) {
	t.Helper()
	started := time.Now()
	measurement := RequestMeasurement{StartedAt: started, MaxTokens: 16, DiagnosticState: "pending"}
	return readStreamingCompletion(context.Background(), strings.NewReader(body), started, started, measurement)
}

// TestCompleteRecordsRequestBytes asserts the client records the actual
// marshaled payload size of the chat request it sends.
func TestCompleteRecordsRequestBytes(t *testing.T) {
	receivedBytes := -1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		receivedBytes = len(body)
		w.Header().Set("Content-Type", contentTypeJSON)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok","tool_calls":null}}]}`))
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	config := RequestedConfiguration{Temperature: 0, TopP: 1}
	result, class := client.Complete(context.Background(), "m",
		[]chatMessage{{Role: "user", Content: "hello"}}, syntheticWorkload{}, config, 4, false)
	if class != "" {
		t.Fatalf("complete class=%q result=%+v", class, result)
	}
	if receivedBytes <= 0 || result.Measure.RequestBytes != receivedBytes {
		t.Fatalf("request bytes = %d, server received %d", result.Measure.RequestBytes, receivedBytes)
	}
}

// TestCompleteOversizedRequestRecordsNoBytes asserts the over-limit
// classification path: a request ceiling below the payload size rejects with
// "request_failed" and records no request bytes, matching the pre-refactor
// semantics where RequestBytes was only stamped on the success path.
func TestCompleteOversizedRequestRecordsNoBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("oversized request must not reach the server")
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	config := RequestedConfiguration{Temperature: 0, TopP: 1,
		Retrieval: &RetrievalOptions{MaxRequestBytes: 1}}
	result, class := client.Complete(context.Background(), "m",
		[]chatMessage{{Role: "user", Content: "hello"}}, syntheticWorkload{}, config, 4, false)
	if class != "request_failed" || result.Measure.ErrorClass != "request_failed" {
		t.Fatalf("oversized request class=%q measure=%+v", class, result.Measure)
	}
	if result.Measure.RequestBytes != 0 {
		t.Fatalf("oversized request recorded request bytes = %d", result.Measure.RequestBytes)
	}
}

func TestCompleteRequestConstructionFailureRetainsMarshaledBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request construction failure must not reach the server")
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}

	result, class := client.Complete(nil, "m",
		[]chatMessage{{Role: "user", Content: "hello"}}, syntheticWorkload{},
		RequestedConfiguration{Temperature: 0, TopP: 1}, 4, false)
	if class != "request_failed" || result.Measure.ErrorClass != "request_failed" {
		t.Fatalf("construction failure class=%q measure=%+v", class, result.Measure)
	}
	if result.Measure.RequestBytes <= 0 {
		t.Fatalf("request construction failure lost marshaled request size: %+v", result.Measure)
	}
}
