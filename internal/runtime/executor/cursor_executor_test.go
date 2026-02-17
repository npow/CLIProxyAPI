package executor

import (
	"encoding/binary"
	"net/http"
	"strings"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestGenerateCursorChecksum(t *testing.T) {
	machineID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	// Use a fixed timestamp (in milliseconds) to get deterministic output
	cs1 := generateCursorChecksumAtMillis(machineID, 1700000000000)
	cs2 := generateCursorChecksumAtMillis(machineID, 1700000000000)

	if cs1 != cs2 {
		t.Errorf("checksum not deterministic: %q != %q", cs1, cs2)
	}

	// Should end with machineID
	if !strings.HasSuffix(cs1, machineID) {
		t.Errorf("checksum should end with machineID, got %q", cs1)
	}

	// Should have a base64 prefix before machineID
	prefix := strings.TrimSuffix(cs1, machineID)
	if len(prefix) == 0 {
		t.Error("checksum should have a base64 prefix")
	}

	// Different timestamps should produce different checksums
	cs3 := generateCursorChecksumAtMillis(machineID, 2000000000000)
	prefix3 := strings.TrimSuffix(cs3, machineID)
	if prefix == prefix3 {
		t.Errorf("different timestamps should produce different prefixes: %q == %q", prefix, prefix3)
	}
}

func TestEncodeDecodeCursorProto(t *testing.T) {
	messages := []cursorMessage{
		{Role: "system", Content: "You are a helpful assistant."},
		{Role: "user", Content: "Hello, world!"},
	}

	encoded, err := encodeCursorChatRequest("claude-4.5-sonnet", messages)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	// Verify envelope structure: [flags:1][length:4][payload]
	if len(encoded) < 5 {
		t.Fatalf("encoded too short: %d bytes", len(encoded))
	}
	if encoded[0] != 0 {
		t.Errorf("expected flags=0, got %d", encoded[0])
	}
	payloadLen := binary.BigEndian.Uint32(encoded[1:5])
	if int(payloadLen) != len(encoded)-5 {
		t.Errorf("envelope length mismatch: header says %d, actual %d", payloadLen, len(encoded)-5)
	}

	// Verify we can decode the envelope
	payload, consumed, err := decodeConnectEnvelope(encoded)
	if err != nil {
		t.Fatalf("decode envelope failed: %v", err)
	}
	if consumed != len(encoded) {
		t.Errorf("consumed %d bytes, expected %d", consumed, len(encoded))
	}

	// Outer payload is StreamUnifiedChatWithToolsRequest: field 1 = inner Request
	innerReq, ok := extractBytesField(payload, 1)
	if !ok {
		t.Fatal("inner Request (field 1) not found in outer message")
	}

	// Inner Request field 5 = Model nested message
	modelBytes, ok := extractBytesField(innerReq, 5)
	if !ok {
		t.Fatal("Model (field 5) not found in inner Request")
	}

	// Model field 1 = name string
	model, ok := extractStringField(modelBytes, 1)
	if !ok {
		t.Fatal("model name (field 1) not found in Model message")
	}
	if model != "claude-4.5-sonnet" {
		t.Errorf("expected model %q, got %q", "claude-4.5-sonnet", model)
	}

	// Verify conversationId (field 23) is present in inner Request
	convID, ok := extractStringField(innerReq, 23)
	if !ok {
		t.Fatal("conversationId (field 23) not found in inner Request")
	}
	if convID == "" {
		t.Error("conversationId should not be empty")
	}

	// Verify chatMode (field 54) = "Ask"
	chatMode, ok := extractStringField(innerReq, 54)
	if !ok {
		t.Fatal("chatMode (field 54) not found in inner Request")
	}
	if chatMode != "Ask" {
		t.Errorf("expected chatMode %q, got %q", "Ask", chatMode)
	}
}

func TestDecodeCursorStreamChunk(t *testing.T) {
	// Build a test envelope matching Cursor response format:
	// outer payload -> field 2 (ResponseWrapper) -> field 1 (text)
	wrapper := encodeStringField(1, "Hello from Cursor")
	outerPayload := encodeBytesField(2, wrapper)
	envelope := encodeConnectEnvelope(outerPayload)

	text, err := decodeCursorStreamChunk(envelope)
	if err != nil {
		t.Fatalf("decode stream chunk failed: %v", err)
	}
	if text != "Hello from Cursor" {
		t.Errorf("expected %q, got %q", "Hello from Cursor", text)
	}
}

func TestDecodeCursorStreamChunkTrailers(t *testing.T) {
	// Trailers envelope has flags=2
	trailerData := []byte("grpc-status:0")
	envelope := make([]byte, 5+len(trailerData))
	envelope[0] = 2 // flags = trailers
	binary.BigEndian.PutUint32(envelope[1:5], uint32(len(trailerData)))
	copy(envelope[5:], trailerData)

	text, err := decodeCursorStreamChunk(envelope)
	if err != nil {
		t.Fatalf("decode trailers failed: %v", err)
	}
	if text != "" {
		t.Errorf("expected empty text for trailers, got %q", text)
	}
}

func TestDecodeCursorResponse(t *testing.T) {
	// Build a test envelope: field 2 (ResponseWrapper) -> field 1 (text)
	wrapper := encodeStringField(1, "Complete response text")
	outerPayload := encodeBytesField(2, wrapper)
	envelope := encodeConnectEnvelope(outerPayload)

	text, err := decodeCursorResponse(envelope)
	if err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if text != "Complete response text" {
		t.Errorf("expected %q, got %q", "Complete response text", text)
	}
}

func TestDecodeCursorFullResponse(t *testing.T) {
	// Build multiple envelopes with the correct field 2 -> field 1 nesting
	buildEnvelope := func(text string) []byte {
		wrapper := encodeStringField(1, text)
		outerPayload := encodeBytesField(2, wrapper)
		return encodeConnectEnvelope(outerPayload)
	}
	env1 := buildEnvelope("Hello ")
	env2 := buildEnvelope("World")
	combined := append(env1, env2...)

	text := decodeCursorFullResponse(combined)
	if text != "Hello World" {
		t.Errorf("expected %q, got %q", "Hello World", text)
	}
}

func TestDecodeCursorFullResponseWithTrailers(t *testing.T) {
	// Build envelope with text + trailers envelope
	wrapper := encodeStringField(1, "Response text")
	outerPayload := encodeBytesField(2, wrapper)
	env1 := encodeConnectEnvelope(outerPayload)

	// Trailers envelope (flags=2)
	trailerData := []byte("grpc-status:0")
	trailer := make([]byte, 5+len(trailerData))
	trailer[0] = 2
	binary.BigEndian.PutUint32(trailer[1:5], uint32(len(trailerData)))
	copy(trailer[5:], trailerData)

	combined := append(env1, trailer...)
	text := decodeCursorFullResponse(combined)
	if text != "Response text" {
		t.Errorf("expected %q, got %q", "Response text", text)
	}
}

func TestCursorRequestHeaders(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"session_token": "test_token_123",
			"machine_id":    "test-machine-id",
		},
	}

	req, err := http.NewRequest(http.MethodPost, "https://example.com/test", nil)
	if err != nil {
		t.Fatalf("create request failed: %v", err)
	}

	e := NewCursorExecutor(nil)
	if errPrep := e.PrepareRequest(req, auth); errPrep != nil {
		t.Fatalf("PrepareRequest failed: %v", errPrep)
	}

	// Verify required headers
	expectedTZ := time.Now().Location().String()
	if expectedTZ == "" || expectedTZ == "Local" {
		expectedTZ = "UTC"
	}

	tests := []struct {
		header   string
		expected string
	}{
		{"Authorization", "Bearer test_token_123"},
		{"Content-Type", "application/connect+proto"},
		{"Connect-Protocol-Version", "1"},
		{"Connect-Accept-Encoding", "gzip"},
		{"User-Agent", "connect-es/1.6.1"},
		{"x-cursor-client-version", cursorClientVersion},
		{"x-cursor-client-type", "ide"},
		{"x-cursor-client-device-type", "desktop"},
		{"x-cursor-timezone", expectedTZ},
		{"x-ghost-mode", "true"},
	}

	for _, tc := range tests {
		got := req.Header.Get(tc.header)
		if got != tc.expected {
			t.Errorf("header %q: expected %q, got %q", tc.header, tc.expected, got)
		}
	}

	// Verify dynamically generated headers are present
	for _, h := range []string{"x-cursor-client-os", "x-cursor-client-arch", "x-client-key", "x-session-id", "x-request-id", "x-amzn-trace-id"} {
		if req.Header.Get(h) == "" {
			t.Errorf("%s header not set", h)
		}
	}

	// Verify x-client-key is SHA256 hex of the token
	if got := req.Header.Get("x-client-key"); len(got) != 64 {
		t.Errorf("x-client-key should be 64-char hex string, got len=%d", len(got))
	}

	// Verify x-cursor-checksum is set and contains machine ID
	checksum := req.Header.Get("x-cursor-checksum")
	if checksum == "" {
		t.Error("x-cursor-checksum header not set")
	}
	if !strings.HasSuffix(checksum, "test-machine-id") {
		t.Errorf("x-cursor-checksum should end with machine ID, got %q", checksum)
	}
}

func TestCursorCredentials(t *testing.T) {
	// Test with attributes (config-based auth)
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"session_token": "token_from_config",
			"machine_id":    "machine_from_config",
		},
	}
	token, machineID := cursorCredentials(auth)
	if token != "token_from_config" {
		t.Errorf("expected token %q, got %q", "token_from_config", token)
	}
	if machineID != "machine_from_config" {
		t.Errorf("expected machineID %q, got %q", "machine_from_config", machineID)
	}

	// Test with metadata (file-based auth)
	auth2 := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "token_from_file",
			"machine_id":   "machine_from_file",
		},
	}
	token2, machineID2 := cursorCredentials(auth2)
	if token2 != "token_from_file" {
		t.Errorf("expected token %q, got %q", "token_from_file", token2)
	}
	if machineID2 != "machine_from_file" {
		t.Errorf("expected machineID %q, got %q", "machine_from_file", machineID2)
	}

	// Test with nil auth
	token3, machineID3 := cursorCredentials(nil)
	if token3 != "" || machineID3 != "" {
		t.Errorf("nil auth should return empty strings, got token=%q machineID=%q", token3, machineID3)
	}
}

func TestCursorIdentifier(t *testing.T) {
	e := NewCursorExecutor(nil)
	if e.Identifier() != "cursor" {
		t.Errorf("expected identifier %q, got %q", "cursor", e.Identifier())
	}
}

func TestExtractOpenAIMessages(t *testing.T) {
	payload := []byte(`{"model":"gpt-4o","messages":[{"role":"system","content":"Be helpful"},{"role":"user","content":"Hi"}]}`)
	model, messages := extractOpenAIMessages(payload, "fallback")
	if model != "gpt-4o" {
		t.Errorf("expected model %q, got %q", "gpt-4o", model)
	}
	if len(messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(messages))
	}
	if messages[0].Role != "system" || messages[0].Content != "Be helpful" {
		t.Errorf("unexpected first message: %+v", messages[0])
	}
	if messages[1].Role != "user" || messages[1].Content != "Hi" {
		t.Errorf("unexpected second message: %+v", messages[1])
	}
}

func TestExtractOpenAIMessagesFallbackModel(t *testing.T) {
	payload := []byte(`{"messages":[{"role":"user","content":"Hello"}]}`)
	model, messages := extractOpenAIMessages(payload, "default-model")
	if model != "default-model" {
		t.Errorf("expected fallback model %q, got %q", "default-model", model)
	}
	if len(messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(messages))
	}
}

func TestEncodeCursorChatRequestRequiresModel(t *testing.T) {
	_, err := encodeCursorChatRequest("", nil)
	if err == nil {
		t.Error("expected error for empty model")
	}
}

func TestProtobufVarintRoundTrip(t *testing.T) {
	tests := []uint64{0, 1, 127, 128, 300, 16384, 1<<32 - 1, 1<<63 - 1}
	for _, v := range tests {
		encoded := encodeVarint(v)
		decoded, n, err := decodeVarint(encoded, 0)
		if err != nil {
			t.Errorf("decode varint %d failed: %v", v, err)
			continue
		}
		if n != len(encoded) {
			t.Errorf("varint %d: consumed %d bytes, expected %d", v, n, len(encoded))
		}
		if decoded != v {
			t.Errorf("varint round-trip: expected %d, got %d", v, decoded)
		}
	}
}

func TestEnvelopeRoundTrip(t *testing.T) {
	payload := []byte("test payload data")
	envelope := encodeConnectEnvelope(payload)

	decoded, consumed, err := decodeConnectEnvelope(envelope)
	if err != nil {
		t.Fatalf("decode envelope failed: %v", err)
	}
	if consumed != len(envelope) {
		t.Errorf("consumed %d bytes, expected %d", consumed, len(envelope))
	}
	if string(decoded) != string(payload) {
		t.Errorf("payload mismatch: expected %q, got %q", payload, decoded)
	}
}
