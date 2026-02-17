package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v6/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v6/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const (
	cursorBaseURL       = "https://api2.cursor.sh"
	cursorStreamPath    = "/aiserver.v1.ChatService/StreamUnifiedChatWithTools"
	cursorClientVersion = "2.4.31"
	cursorClientType    = "ide"
)

// CursorExecutor implements a stateless executor for the Cursor IDE API.
// It translates OpenAI-format requests to Cursor's ConnectRPC/protobuf protocol
// and translates the protobuf responses back to OpenAI JSON format.
type CursorExecutor struct {
	cfg *config.Config
}

// NewCursorExecutor creates a new CursorExecutor.
func NewCursorExecutor(cfg *config.Config) *CursorExecutor {
	return &CursorExecutor{cfg: cfg}
}

// Identifier implements cliproxyauth.ProviderExecutor.
func (e *CursorExecutor) Identifier() string { return "cursor" }

// PrepareRequest injects Cursor-specific credentials and headers into the outgoing HTTP request.
func (e *CursorExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	token, machineID := cursorCredentials(auth)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		// x-client-key: SHA256 hex of the token
		h := sha256.Sum256([]byte(token))
		req.Header.Set("x-client-key", hex.EncodeToString(h[:]))
		// x-session-id: UUIDv5 with DNS namespace seeded from token
		req.Header.Set("x-session-id", uuid.NewSHA1(uuid.NameSpaceDNS, []byte(token)).String())
	}
	req.Header.Set("Content-Type", "application/connect+proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Connect-Accept-Encoding", "gzip")
	req.Header.Set("User-Agent", "connect-es/1.6.1")
	req.Header.Set("x-cursor-client-version", cursorClientVersion)
	req.Header.Set("x-cursor-client-type", cursorClientType)
	req.Header.Set("x-cursor-client-os", runtime.GOOS)
	req.Header.Set("x-cursor-client-arch", runtime.GOARCH)
	req.Header.Set("x-cursor-client-device-type", "desktop")
	tz := time.Now().Location().String()
	if tz == "" || tz == "Local" {
		tz = "UTC"
	}
	req.Header.Set("x-cursor-timezone", tz)
	req.Header.Set("x-ghost-mode", "true")
	req.Header.Set("x-request-id", uuid.New().String())
	req.Header.Set("x-amzn-trace-id", "Root="+uuid.New().String())
	if machineID != "" {
		req.Header.Set("x-cursor-checksum", generateCursorChecksum(machineID))
	}
	return nil
}

// HttpRequest injects Cursor credentials and executes the request.
func (e *CursorExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("cursor executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// Execute handles a non-streaming request to Cursor's API.
func (e *CursorExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := newUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.trackFailure(ctx, &err)

	token, _ := cursorCredentials(auth)
	if token == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "cursor executor: missing session token"}
		return
	}

	// Translate request to OpenAI format (internal working format)
	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")
	translated := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, false)

	translated, err = thinking.ApplyThinking(translated, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return resp, err
	}

	// Extract model and messages from translated OpenAI JSON
	model, messages := extractOpenAIMessages(translated, baseModel)

	// Encode to protobuf
	protoPayload, err := encodeCursorChatRequest(model, messages)
	if err != nil {
		return resp, fmt.Errorf("cursor executor: encode request failed: %w", err)
	}

	// Build HTTP request
	url := cursorBaseURL + cursorStreamPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(protoPayload))
	if err != nil {
		return resp, err
	}
	if errPrep := e.PrepareRequest(httpReq, auth); errPrep != nil {
		return resp, errPrep
	}

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	recordAPIRequest(ctx, e.cfg, upstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      protoPayload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 2*time.Minute)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("cursor executor: close response body error: %v", errClose)
		}
	}()
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, _ := io.ReadAll(httpResp.Body)
		appendAPIResponseChunk(ctx, e.cfg, b)
		logWithRequestID(ctx).Debugf("cursor request error, status: %d, message: %s", httpResp.StatusCode, summarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = statusErr{code: httpResp.StatusCode, msg: string(b)}
		return resp, err
	}

	// Read all response data (may contain multiple envelopes)
	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	appendAPIResponseChunk(ctx, e.cfg, body)

	// Check for ConnectRPC error trailers (flags == 2 with JSON error body)
	if len(body) >= 5 && body[0] == 2 {
		payloadLen := int(body[1])<<24 | int(body[2])<<16 | int(body[3])<<8 | int(body[4])
		if 5+payloadLen <= len(body) {
			errBody := body[5 : 5+payloadLen]
			log.Debugf("cursor executor: ConnectRPC error trailers: %s", string(errBody))
			err = statusErr{code: http.StatusBadGateway, msg: string(errBody)}
			return resp, err
		}
	}

	// Decode all protobuf envelopes and concatenate text
	fullText := decodeCursorFullResponse(body)

	// Build OpenAI-format response
	openAIResp := buildOpenAIChatResponse(model, fullText, false)
	reporter.ensurePublished(ctx)

	// Translate back to source format
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, openAIResp, nil)
	resp = cliproxyexecutor.Response{Payload: []byte(out)}
	return resp, nil
}

// ExecuteStream handles a streaming request to Cursor's API.
func (e *CursorExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (stream <-chan cliproxyexecutor.StreamChunk, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := newUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.trackFailure(ctx, &err)

	token, _ := cursorCredentials(auth)
	if token == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "cursor executor: missing session token"}
		return nil, err
	}

	// Translate request to OpenAI format
	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")
	translated := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, true)

	translated, err = thinking.ApplyThinking(translated, req.Model, from.String(), to.String(), e.Identifier())
	if err != nil {
		return nil, err
	}

	// Extract model and messages
	model, messages := extractOpenAIMessages(translated, baseModel)

	// Encode to protobuf
	protoPayload, err := encodeCursorChatRequest(model, messages)
	if err != nil {
		return nil, fmt.Errorf("cursor executor: encode request failed: %w", err)
	}

	// Build HTTP request
	url := cursorBaseURL + cursorStreamPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(protoPayload))
	if err != nil {
		return nil, err
	}
	if errPrep := e.PrepareRequest(httpReq, auth); errPrep != nil {
		return nil, errPrep
	}
	httpReq.Header.Set("Accept", "application/connect+proto")

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	recordAPIRequest(ctx, e.cfg, upstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      protoPayload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, _ := io.ReadAll(httpResp.Body)
		appendAPIResponseChunk(ctx, e.cfg, b)
		logWithRequestID(ctx).Debugf("cursor request error, status: %d, message: %s", httpResp.StatusCode, summarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("cursor executor: close response body error: %v", errClose)
		}
		err = statusErr{code: httpResp.StatusCode, msg: string(b)}
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	stream = out
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("cursor executor: close response body error: %v", errClose)
			}
		}()

		chunkIndex := 0
		var param any
		// Read binary envelope frames from the response body
		buf := make([]byte, 0, 32768)
		readBuf := make([]byte, 8192)
		for {
			n, readErr := httpResp.Body.Read(readBuf)
			if n > 0 {
				buf = append(buf, readBuf[:n]...)
			}

			// Try to decode complete envelopes from buffer
			for len(buf) >= 5 {
				payloadLen := int(buf[1])<<24 | int(buf[2])<<16 | int(buf[3])<<8 | int(buf[4])
				envelopeLen := 5 + payloadLen
				if envelopeLen > len(buf) {
					break // need more data
				}

				envelope := buf[:envelopeLen]
				buf = buf[envelopeLen:]
				appendAPIResponseChunk(ctx, e.cfg, envelope)

				// Check for ConnectRPC error trailers (flags byte == 2)
				if envelope[0] == 2 {
					if len(envelope) > 5 {
						errBody := envelope[5:]
						log.Debugf("cursor executor: stream error trailers: %s", string(errBody))
						out <- cliproxyexecutor.StreamChunk{Err: fmt.Errorf("cursor upstream error: %s", string(errBody))}
					}
					continue
				}

				text, errDecode := decodeCursorStreamChunk(envelope)
				if errDecode != nil {
					log.Debugf("cursor executor: decode stream chunk error: %v", errDecode)
					continue
				}
				if text == "" {
					continue
				}

				// Build SSE line in OpenAI streaming format
				sseData := buildOpenAIStreamChunk(model, text, chunkIndex)
				chunkIndex++

				// Translate through SDK translator
				line := []byte("data: " + string(sseData))
				chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, line, &param)
				for i := range chunks {
					out <- cliproxyexecutor.StreamChunk{Payload: []byte(chunks[i])}
				}
			}

			if readErr != nil {
				if readErr != io.EOF {
					recordAPIResponseError(ctx, e.cfg, readErr)
					reporter.publishFailure(ctx)
					out <- cliproxyexecutor.StreamChunk{Err: readErr}
				}
				break
			}
		}

		// Send final [DONE] chunk
		doneLine := []byte("data: [DONE]")
		doneChunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, doneLine, &param)
		for i := range doneChunks {
			out <- cliproxyexecutor.StreamChunk{Payload: []byte(doneChunks[i])}
		}
		reporter.ensurePublished(ctx)
	}()
	return stream, nil
}

// CountTokens returns an empty response; Cursor has no token count endpoint.
func (e *CursorExecutor) CountTokens(_ context.Context, _ *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

// Refresh is a no-op for Cursor session tokens (they cannot be refreshed via API).
func (e *CursorExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

// --- Helpers ---

// cursorCredentials extracts the session token and machine ID from auth.
func cursorCredentials(auth *cliproxyauth.Auth) (token, machineID string) {
	if auth == nil {
		return "", ""
	}
	if auth.Attributes != nil {
		token = strings.TrimSpace(auth.Attributes["session_token"])
		machineID = strings.TrimSpace(auth.Attributes["machine_id"])
	}
	if token == "" && auth.Metadata != nil {
		if v, ok := auth.Metadata["access_token"].(string); ok {
			token = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["machine_id"].(string); ok {
			machineID = strings.TrimSpace(v)
		}
	}
	return
}

// extractOpenAIMessages parses an OpenAI-format JSON payload into model name and messages.
func extractOpenAIMessages(payload []byte, fallbackModel string) (string, []cursorMessage) {
	model := fallbackModel
	if m := gjson.GetBytes(payload, "model"); m.Exists() {
		model = m.String()
	}

	var messages []cursorMessage
	msgArray := gjson.GetBytes(payload, "messages")
	if msgArray.IsArray() {
		msgArray.ForEach(func(_, value gjson.Result) bool {
			role := value.Get("role").String()
			content := value.Get("content").String()
			if content == "" {
				// Handle array content (multimodal messages)
				parts := value.Get("content")
				if parts.IsArray() {
					var sb strings.Builder
					parts.ForEach(func(_, part gjson.Result) bool {
						if part.Get("type").String() == "text" {
							sb.WriteString(part.Get("text").String())
						}
						return true
					})
					content = sb.String()
				}
			}
			messages = append(messages, cursorMessage{
				Role:    role,
				Content: content,
			})
			return true
		})
	}
	return model, messages
}

// decodeCursorFullResponse reads all envelopes from a full response body
// and concatenates the text content.
func decodeCursorFullResponse(data []byte) string {
	var sb strings.Builder
	offset := 0
	for offset < len(data) {
		if offset+5 > len(data) {
			break
		}
		// Skip trailers envelopes (flags == 2)
		if data[offset] == 2 {
			_, consumed, err := decodeConnectEnvelope(data[offset:])
			if err != nil {
				break
			}
			offset += consumed
			continue
		}
		text, err := decodeCursorStreamChunk(data[offset:])
		if err != nil {
			break
		}
		sb.WriteString(text)
		_, consumed, _ := decodeConnectEnvelope(data[offset:])
		offset += consumed
	}
	return sb.String()
}

// buildOpenAIChatResponse constructs an OpenAI chat completion JSON response.
func buildOpenAIChatResponse(model, content string, stream bool) []byte {
	resp := map[string]any{
		"id":      "chatcmpl-cursor-" + fmt.Sprintf("%d", time.Now().UnixNano()),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]string{
					"role":    "assistant",
					"content": content,
				},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]int{
			"prompt_tokens":     0,
			"completion_tokens": 0,
			"total_tokens":      0,
		},
	}
	b, _ := json.Marshal(resp)
	return b
}

// buildOpenAIStreamChunk constructs an OpenAI streaming chunk JSON payload.
func buildOpenAIStreamChunk(model, delta string, index int) []byte {
	chunk := map[string]any{
		"id":      "chatcmpl-cursor-" + fmt.Sprintf("%d", time.Now().UnixNano()),
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{
				"index": 0,
				"delta": map[string]string{
					"role":    "assistant",
					"content": delta,
				},
			},
		},
	}
	// First chunk should include role
	if index > 0 {
		choices := chunk["choices"].([]map[string]any)
		choices[0]["delta"] = map[string]string{
			"content": delta,
		}
	}
	b, _ := json.Marshal(chunk)
	return b
}
