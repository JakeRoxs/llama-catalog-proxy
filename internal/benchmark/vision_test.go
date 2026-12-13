package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"net/url"
	"testing"
)

func TestBuildVisionFixtureIsDeterministicAndHasKnownQuadrants(t *testing.T) {
	first, err := BuildVisionFixture()
	if err != nil {
		t.Fatal(err)
	}
	second, err := BuildVisionFixture()
	if err != nil {
		t.Fatal(err)
	}
	if first.MIMEType != "image/png" || first.Width != VisionImageWidth ||
		first.Height != VisionImageHeight || first.Expected != "red, green, blue, yellow" ||
		len(first.PNG) == 0 || len(first.PNG) > MaxVisionImageBytes ||
		!bytes.Equal(first.PNG, second.PNG) {
		t.Fatalf("unexpected or nondeterministic fixture: %+v", first)
	}
	decoded, err := png.Decode(bytes.NewReader(first.PNG))
	if err != nil {
		t.Fatal(err)
	}
	points := []struct {
		x, y int
		want [3]uint32
	}{
		{8, 8, [3]uint32{220 * 257, 30 * 257, 30 * 257}},
		{56, 8, [3]uint32{20 * 257, 180 * 257, 40 * 257}},
		{8, 56, [3]uint32{25 * 257, 70 * 257, 210 * 257}},
		{56, 56, [3]uint32{230 * 257, 200 * 257, 20 * 257}},
	}
	for _, point := range points {
		r, g, b, _ := decoded.At(point.x, point.y).RGBA()
		if [3]uint32{r, g, b} != point.want {
			t.Fatalf("pixel (%d,%d) = (%d,%d,%d), want %v", point.x, point.y, r, g, b, point.want)
		}
	}
}

func TestMultimodalChatMessageUsesDataURLWithoutChangingTextShape(t *testing.T) {
	text, err := json.Marshal(chatMessage{Role: "user", Content: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if string(text) != `{"role":"user","content":"hello"}` {
		t.Fatalf("text message shape changed: %s", text)
	}
	encoded, err := json.Marshal(chatMessage{
		Role: "user", Content: "describe", Images: []imagePart{{MIMEType: "image/png", Data: []byte{1, 2, 3}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var message map[string]any
	if err := json.Unmarshal(encoded, &message); err != nil {
		t.Fatal(err)
	}
	parts, ok := message["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("multimodal content = %#v", message["content"])
	}
	imageContent := parts[1].(map[string]any)
	imageURL := imageContent["image_url"].(map[string]any)["url"]
	if imageContent["type"] != "image_url" ||
		imageURL != "data:image/png;base64,AQID" {
		t.Fatalf("multimodal image URL = %#v", imageContent)
	}
}

func TestWorkloadInputDigestIncludesTransientImageBytes(t *testing.T) {
	first := []chatMessage{{Role: "user", Content: "same", Images: []imagePart{{MIMEType: "image/png", Data: []byte{1, 2, 3}}}}}
	second := []chatMessage{{Role: "user", Content: "same", Images: []imagePart{{MIMEType: "image/png", Data: []byte{1, 2, 4}}}}}
	if workloadInputDigest(first) == workloadInputDigest(second) {
		t.Fatal("image bytes were omitted from workload input digest")
	}
}

func TestVisionConfigurationRequiresAcknowledgementAndEnforcesBounds(t *testing.T) {
	options := testRunOptions(nil)
	options.Client = &APIClient{}
	options.WorkloadMode = WorkloadVision
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("vision mode accepted missing unknown-capability acknowledgement")
	}
	options.AllowUnknownVisionCapability = true
	options.Streaming = true
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("vision mode accepted streaming")
	}
	options.Streaming = false
	options.Repetitions = 2
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("vision mode accepted more than one repetition")
	}
	options.Repetitions = 1
	options.MaxOutput = MaxVisionOutputTokens + 1
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("vision mode accepted oversized output-token limit")
	}
	options.MaxOutput = 0
	config, err := requestedConfiguration(options)
	if err != nil || config.MaxOutput != MaxVisionOutputTokens || !config.VisionUnknownAcknowledged {
		t.Fatalf("bounded vision configuration = %+v, err=%v", config, err)
	}
}

func TestVisionChatRequestRejectsImageAboveRawByteCap(t *testing.T) {
	origin, err := url.Parse("http://127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	message := chatMessage{Role: "user", Content: "describe", Images: []imagePart{{
		MIMEType: "image/png", Data: bytes.Repeat([]byte{1}, MaxVisionImageBytes+1),
	}}}
	request, _, err := buildChatRequest(context.Background(), origin, chatRequestOptions{
		config: RequestedConfiguration{Temperature: 0, TopP: 1}, model: "m",
		messages: []chatMessage{message}, workload: syntheticWorkload{}, maxTokens: 1,
	})
	if err == nil || request != nil {
		t.Fatalf("oversized raw image accepted: request=%v err=%v", request, err)
	}
}
