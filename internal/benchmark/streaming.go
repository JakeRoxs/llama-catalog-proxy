package benchmark

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

const (
	maxStreamEventBytes = 64 << 10
	maxStreamEvents     = 16384
	maxStreamToolCalls  = 16
	maxStreamToolArgs   = 1024
	maxStreamTokenCount = 1000000
)

type streamToolCall struct {
	ID        string
	Type      string
	Name      string
	Arguments strings.Builder
}

type streamCompletion struct {
	Content   strings.Builder
	Tools     []streamToolCall
	Measure   RequestMeasurement
	Finished  bool
	BytesRead int
}

type streamChoiceEvent struct {
	Delta struct {
		Content          string `json:"content"`
		Reasoning        string `json:"reasoning"`
		ReasoningContent string `json:"reasoning_content"`
		ToolCalls        []struct {
			Index    int    `json:"index"`
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

type streamDataEvent struct {
	Choices []streamChoiceEvent `json:"choices"`
	Timings struct {
		DraftN         *int `json:"draft_n"`
		DraftNAccepted *int `json:"draft_n_accepted"`
	} `json:"timings"`
	Usage *struct {
		PromptTokens     *int `json:"prompt_tokens"`
		CompletionTokens *int `json:"completion_tokens"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// streamAccumulator holds the line-level state of the SSE read loop: the
// accumulated event buffer, the event count, and whether a terminal [DONE]
// marker was seen.
type streamAccumulator struct {
	event        strings.Builder
	eventCount   int
	receivedDone bool
}

func (a *streamAccumulator) appendData(trimmed string) {
	data := strings.TrimPrefix(trimmed, "data:")
	if strings.HasPrefix(data, " ") {
		data = data[1:]
	}
	if a.event.Len() > 0 {
		a.event.WriteByte('\n')
	}
	a.event.WriteString(data)
}

// readStreamingCompletion parses a bounded SSE chat-completions stream into
// a chatResult. It returns an empty error class on success. The read loop,
// event consumption, and final assembly each live in their own helper so the
// control flow stays reviewable.
func readStreamingCompletion(ctx context.Context, body io.Reader, started time.Time, responseStarted time.Time, measurement RequestMeasurement) (chatResult, string) {
	result := streamCompletion{
		Tools:     make([]streamToolCall, 0, 2),
		Measure:   measurement,
		BytesRead: 0,
	}
	result.Measure.ResponseStartMS = durationMS(started, responseStarted)
	limited := &io.LimitedReader{R: body, N: maxChatResponseBytes + 1}
	reader := bufio.NewReaderSize(limited, 4096)
	acc := &streamAccumulator{}
	if class := readStreamLines(ctx, reader, &result, acc, started); class != "" {
		return finishStreamError(&result, started, class)
	}
	result.Measure.ResponseBytes = result.BytesRead
	result.Measure.EndedAt = time.Now()
	result.Measure.StreamEndMS = durationMS(started, result.Measure.EndedAt)
	if !result.Finished {
		return chatResult{Measure: result.Measure}, "stream_incomplete"
	}
	return assembleStreamCompletion(&result, started)
}

// readStreamLines runs the bounded SSE read loop. It returns an empty string
// when the stream completed cleanly (terminal marker seen after a finished
// stream) or an error class when the loop failed or ended prematurely.
func readStreamLines(ctx context.Context, reader *bufio.Reader, result *streamCompletion, acc *streamAccumulator, started time.Time) string {
	for {
		if class := streamContextClass(ctx); class != "" {
			return class
		}
		line, err := reader.ReadString('\n')
		result.BytesRead += len(line)
		if class := streamLimitClass(result, acc, line); class != "" {
			return class
		}
		class, stop := streamLineEvent(ctx, acc, result, line, started)
		if stop {
			return ""
		}
		if class != "" {
			return class
		}
		if err != nil {
			return endStreamRead(err, ctx, acc, result, started)
		}
	}
}

// streamLineEvent handles one raw SSE line: blank lines consume the pending
// event, data: lines accumulate into it, and everything else is ignored. The
// stop flag is true when the stream finished with its terminal [DONE] marker
// seen after the final event was consumed.
func streamLineEvent(ctx context.Context, acc *streamAccumulator, result *streamCompletion, line string, started time.Time) (string, bool) {
	trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if trimmed == "" {
		return handleStreamEvent(ctx, acc, result, started)
	}
	if strings.HasPrefix(trimmed, "data:") {
		acc.appendData(trimmed)
	}
	return "", false
}

// endStreamRead classifies the end of the read loop: a clean terminal marker
// ends it successfully; EOF without a marker is an incomplete stream; any
// other read error is a transport failure.
func endStreamRead(err error, ctx context.Context, acc *streamAccumulator, result *streamCompletion, started time.Time) string {
	if err != io.EOF {
		return "stream_failed"
	}
	class, stop := handleStreamEvent(ctx, acc, result, started)
	if stop {
		return ""
	}
	if class != "" {
		return class
	}
	return "stream_incomplete"
}

// handleStreamEvent consumes one accumulated SSE event. It returns an error
// class (empty on success) and a stop flag meaning the read loop should end
// cleanly: the stream finished and the terminal [DONE] marker was seen.
func handleStreamEvent(ctx context.Context, acc *streamAccumulator, result *streamCompletion, started time.Time) (string, bool) {
	if acc.event.Len() == 0 {
		return "", false
	}
	acc.eventCount++
	if acc.eventCount > maxStreamEvents {
		return "stream_limit", false
	}
	data := strings.TrimSpace(acc.event.String())
	acc.event.Reset()
	if data == "[DONE]" {
		acc.receivedDone = true
	} else if class := consumeStreamEvent(ctx, data, started, result); class != "" {
		return class, false
	}
	if result.Finished && acc.receivedDone {
		return "", true
	}
	return "", false
}

// streamContextClass maps a context failure of the read loop to its error
// class; it returns "" when the context is still live.
func streamContextClass(ctx context.Context) string {
	err := ctx.Err()
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "request_timeout"
	}
	return "request_canceled"
}

// streamLimitClass enforces the total response byte cap and the per-event
// buffer cap; it returns "" when both are within bounds.
func streamLimitClass(result *streamCompletion, acc *streamAccumulator, line string) string {
	if result.BytesRead > maxChatResponseBytes {
		return "stream_limit"
	}
	if len(acc.event.String())+len(line) > maxStreamEventBytes {
		return "stream_limit"
	}
	return ""
}

// consumeStreamEvent parses and applies one JSON data event. It returns an
// error class (empty when the event was applied cleanly).
func consumeStreamEvent(ctx context.Context, data string, started time.Time, result *streamCompletion) string {
	if class := streamContextClass(ctx); class != "" {
		return class
	}
	var parsed streamDataEvent
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return "response_invalid"
	}
	if class := validateStreamEvent(&parsed); class != "" {
		return class
	}
	applyStreamUsage(&parsed, result)
	for _, choice := range parsed.Choices {
		if class := applyStreamChoice(choice, result, started); class != "" {
			return class
		}
	}
	return ""
}

// validateStreamEvent checks the server-reported error payload and the
// bounded token-count fields of a data event. It returns an error class
// (empty when valid).
func validateStreamEvent(parsed *streamDataEvent) string {
	if len(parsed.Error) > 0 && string(parsed.Error) != "null" {
		return "stream_error"
	}
	if parsed.Timings.DraftN != nil && !validStreamTokenCount(*parsed.Timings.DraftN) {
		return "response_invalid"
	}
	if parsed.Timings.DraftNAccepted != nil && !validStreamTokenCount(*parsed.Timings.DraftNAccepted) {
		return "response_invalid"
	}
	if parsed.Usage != nil && (!validOptionalStreamToken(parsed.Usage.PromptTokens) ||
		!validOptionalStreamToken(parsed.Usage.CompletionTokens)) {
		return "response_invalid"
	}
	return ""
}

func validStreamTokenCount(value int) bool {
	return value >= 0 && value <= maxStreamTokenCount
}

func validOptionalStreamToken(value *int) bool {
	return value == nil || validStreamTokenCount(*value)
}

// applyStreamUsage records the accepted draft and usage token counts from a
// data event. Invalid values were already rejected by validateStreamEvent.
func applyStreamUsage(parsed *streamDataEvent, result *streamCompletion) {
	if parsed.Timings.DraftN != nil {
		value := *parsed.Timings.DraftN
		result.Measure.DraftTokens = &value
	}
	if parsed.Timings.DraftNAccepted != nil {
		value := *parsed.Timings.DraftNAccepted
		result.Measure.DraftAccepted = &value
	}
	if parsed.Usage == nil {
		return
	}
	if parsed.Usage.PromptTokens != nil {
		value := *parsed.Usage.PromptTokens
		result.Measure.StreamPromptTokens = &value
	}
	if parsed.Usage.CompletionTokens != nil {
		value := *parsed.Usage.CompletionTokens
		result.Measure.StreamCompletionTokens = &value
	}
}

// applyStreamChoice applies one choice of a data event: reasoning and content
// deltas plus tool-call deltas. It returns an error class (empty on success).
func applyStreamChoice(choice streamChoiceEvent, result *streamCompletion, started time.Time) string {
	delta := choice.Delta
	if delta.Reasoning != "" || delta.ReasoningContent != "" {
		markFirst(&result.Measure.FirstOutputMS, started)
		markFirst(&result.Measure.FirstReasoningMS, started)
	}
	if class := applyStreamContentDelta(delta.Content, result, started); class != "" {
		return class
	}
	for _, call := range delta.ToolCalls {
		if class := applyStreamToolCall(call, result, started); class != "" {
			return class
		}
	}
	if choice.FinishReason != nil {
		if class := applyStreamFinishReason(*choice.FinishReason, result); class != "" {
			return class
		}
	}
	return ""
}

// applyStreamContentDelta records a content delta, marking first-answer
// timing and enforcing the response byte cap.
func applyStreamContentDelta(content string, result *streamCompletion, started time.Time) string {
	if content == "" {
		return ""
	}
	markFirst(&result.Measure.FirstOutputMS, started)
	markFirst(&result.Measure.FirstAnswerMS, started)
	if result.Content.Len()+len(content) > maxChatResponseBytes {
		return "stream_limit"
	}
	result.Content.WriteString(content)
	return ""
}

// applyStreamToolCall merges one streamed tool-call fragment into the
// accumulating tool call at its index.
func applyStreamToolCall(call streamToolCallFragment, result *streamCompletion, started time.Time) string {
	if call.ID != "" || call.Type != "" || call.Function.Name != "" || call.Function.Arguments != "" {
		markFirst(&result.Measure.FirstOutputMS, started)
	}
	tool, class := streamToolAt(result, call.Index)
	if class != "" {
		return class
	}
	return mergeStreamToolFragment(tool, call, result, started)
}

// streamToolCallFragment is the wire form of one streamed tool-call delta.
type streamToolCallFragment struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// streamToolAt grows the tool-call slice to the fragment index and returns
// the slot, or an error class when the index is out of bounds.
func streamToolAt(result *streamCompletion, index int) (*streamToolCall, string) {
	if index < 0 || index >= maxStreamToolCalls {
		return nil, "response_invalid"
	}
	for len(result.Tools) <= index {
		result.Tools = append(result.Tools, streamToolCall{})
	}
	return &result.Tools[index], ""
}

// mergeStreamToolFragment applies a validated fragment's fields to its slot.
func mergeStreamToolFragment(tool *streamToolCall, call streamToolCallFragment, result *streamCompletion, started time.Time) string {
	if call.ID != "" {
		if len(call.ID) > 128 {
			return "response_invalid"
		}
		tool.ID = call.ID
	}
	if call.Type != "" {
		tool.Type = call.Type
	}
	if call.Function.Name != "" {
		if len(call.Function.Name) > 128 {
			return "response_invalid"
		}
		tool.Name += call.Function.Name
		if tool.Type == "" {
			tool.Type = "function"
		}
	}
	if call.Function.Arguments != "" {
		markFirst(&result.Measure.FirstOutputMS, started)
		if tool.Arguments.Len()+len(call.Function.Arguments) > maxStreamToolArgs {
			return "stream_limit"
		}
		tool.Arguments.WriteString(call.Function.Arguments)
	}
	return ""
}

// applyStreamFinishReason records the choice's finish reason and marks the
// stream finished when it is non-empty.
func applyStreamFinishReason(reason string, result *streamCompletion) string {
	if len(reason) > 64 {
		return "response_invalid"
	}
	result.Measure.FinishReason = reason
	result.Finished = reason != ""
	return ""
}

// assembleStreamCompletion converts a finished stream into the public
// chatResult, validating every accumulated tool call first.
func assembleStreamCompletion(result *streamCompletion, started time.Time) (chatResult, string) {
	toolCalls, class := streamToolCalls(result.Tools)
	if class != "" {
		return chatResult{Measure: result.Measure}, class
	}
	result.Measure.OutputBytes = result.Content.Len()
	for _, tool := range toolCalls {
		result.Measure.OutputBytes += len(tool.Function.Arguments)
	}
	return chatResult{Content: result.Content.String(), ToolCalls: toolCalls, Measure: result.Measure}, ""
}

// streamToolCalls converts accumulated stream tool calls into the public
// toolCall type, rejecting incomplete or oversized calls.
func streamToolCalls(tools []streamToolCall) ([]toolCall, string) {
	toolCalls := make([]toolCall, 0, len(tools))
	for _, tool := range tools {
		if tool.ID == "" || tool.Name == "" || tool.Type != "function" || tool.Arguments.Len() > maxStreamToolArgs {
			return nil, "response_invalid"
		}
		toolCalls = append(toolCalls, toolCall{
			ID: tool.ID, Type: tool.Type,
			Function: toolFunction{Name: tool.Name, Arguments: tool.Arguments.String()},
		})
	}
	return toolCalls, ""
}

func finishStreamError(result *streamCompletion, started time.Time, class string) (chatResult, string) {
	result.Measure.ErrorClass = class
	result.Measure.ResponseBytes = result.BytesRead
	result.Measure.EndedAt = time.Now()
	result.Measure.StreamEndMS = durationMS(started, result.Measure.EndedAt)
	return chatResult{Measure: result.Measure}, class
}

func durationMS(start, end time.Time) *float64 {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return nil
	}
	value := float64(end.Sub(start)) / float64(time.Millisecond)
	return &value
}

func markFirst(target **float64, started time.Time) {
	if *target == nil {
		*target = durationMS(started, time.Now())
	}
}
