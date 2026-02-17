package executor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"time"

	"github.com/google/uuid"
)

// cursorMessage represents a single message in the Cursor chat request.
type cursorMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// cursorRoleToInt maps OpenAI role strings to Cursor's integer role values.
func cursorRoleToInt(role string) int {
	switch role {
	case "user":
		return 1
	case "assistant":
		return 2
	case "system":
		return 3
	default:
		return 1
	}
}

// --- Protobuf wire-format helpers (no codegen, no proto dependency) ---

// encodeVarint encodes a uint64 as a protobuf varint.
func encodeVarint(v uint64) []byte {
	buf := make([]byte, binary.MaxVarintLen64)
	n := binary.PutUvarint(buf, v)
	return buf[:n]
}

// encodeTag encodes a protobuf field tag (field number + wire type).
func encodeTag(fieldNumber int, wireType int) []byte {
	return encodeVarint(uint64(fieldNumber<<3 | wireType))
}

// encodeStringField encodes a length-delimited string as a protobuf field.
func encodeStringField(fieldNumber int, s string) []byte {
	tag := encodeTag(fieldNumber, 2)
	data := []byte(s)
	length := encodeVarint(uint64(len(data)))
	out := make([]byte, 0, len(tag)+len(length)+len(data))
	out = append(out, tag...)
	out = append(out, length...)
	out = append(out, data...)
	return out
}

// encodeBytesField encodes a length-delimited byte slice as a protobuf field.
func encodeBytesField(fieldNumber int, data []byte) []byte {
	tag := encodeTag(fieldNumber, 2)
	length := encodeVarint(uint64(len(data)))
	out := make([]byte, 0, len(tag)+len(length)+len(data))
	out = append(out, tag...)
	out = append(out, length...)
	out = append(out, data...)
	return out
}

// encodeVarintField encodes a varint value as a protobuf field.
func encodeVarintField(fieldNumber int, v uint64) []byte {
	tag := encodeTag(fieldNumber, 0)
	val := encodeVarint(v)
	out := make([]byte, 0, len(tag)+len(val))
	out = append(out, tag...)
	out = append(out, val...)
	return out
}

// encodeConnectEnvelope wraps protobuf data in a ConnectRPC envelope.
// Format: [flags:1 byte][length:4 bytes big-endian][payload]
func encodeConnectEnvelope(payload []byte) []byte {
	envelope := make([]byte, 5+len(payload))
	envelope[0] = 0 // flags: 0 = uncompressed
	binary.BigEndian.PutUint32(envelope[1:5], uint32(len(payload)))
	copy(envelope[5:], payload)
	return envelope
}

// --- Cursor request encoding ---
// Proto schema (reverse-engineered from Cursor IDE traffic):
//
//	message StreamUnifiedChatWithToolsRequest {
//	    Request request = 1;
//	}
//	message Request {
//	    repeated Message messages = 1;
//	    int32 unknown2 = 2;
//	    Instruction instruction = 3;
//	    int32 unknown4 = 4;
//	    Model model = 5;
//	    string webTool = 8;
//	    int32 unknown13 = 13;
//	    CursorSetting cursorSetting = 15;
//	    int32 unknown19 = 19;
//	    string conversationId = 23;
//	    Metadata metadata = 26;
//	    int32 unknown27 = 27;
//	    repeated MessageId messageIds = 30;
//	    int32 largeContext = 35;
//	    int32 unknown38 = 38;
//	    int32 chatModeEnum = 46;
//	    string unknown47 = 47;
//	    int32 unknown48..51 = 48..51;
//	    int32 unknown53 = 53;
//	    string chatMode = 54;
//	}
//	message Message {
//	    string content = 1;
//	    int32 role = 2;  // 1=user, 2=assistant, 3=system
//	    string messageId = 13;
//	    int32 chatModeEnum = 47;  // for user messages
//	}
//	message Model {
//	    string name = 1;
//	    bytes empty = 4;
//	}

// encodeCursorMessage encodes a single chat message for the unified request.
// The msgID is passed in so the same ID can be used in the MessageId repeated field.
func encodeCursorMessage(msg cursorMessage, msgID string) []byte {
	var out []byte
	out = append(out, encodeStringField(1, msg.Content)...)
	out = append(out, encodeVarintField(2, uint64(cursorRoleToInt(msg.Role)))...)
	out = append(out, encodeStringField(13, msgID)...)
	if msg.Role == "user" {
		out = append(out, encodeVarintField(47, 1)...) // chatModeEnum
	}
	return out
}

// encodeCursorModel encodes the Model nested message.
func encodeCursorModel(name string) []byte {
	var out []byte
	out = append(out, encodeStringField(1, name)...)
	out = append(out, encodeBytesField(4, []byte{})...) // empty bytes field
	return out
}

// encodeCursorSetting encodes the CursorSetting nested message.
func encodeCursorSetting() []byte {
	var out []byte
	out = append(out, encodeStringField(1, "cursor\\aisettings")...)
	out = append(out, encodeBytesField(3, []byte{})...)
	var u6 []byte
	u6 = append(u6, encodeBytesField(1, []byte{})...)
	u6 = append(u6, encodeBytesField(2, []byte{})...)
	out = append(out, encodeBytesField(6, u6)...)
	out = append(out, encodeVarintField(8, 1)...)
	out = append(out, encodeVarintField(9, 1)...)
	return out
}

// encodeCursorMetadata encodes the Metadata nested message.
func encodeCursorMetadata() []byte {
	var out []byte
	out = append(out, encodeStringField(1, runtime.GOOS)...)
	out = append(out, encodeStringField(2, runtime.GOARCH)...)
	out = append(out, encodeStringField(3, "1.0.0")...)
	out = append(out, encodeStringField(4, "")...)
	out = append(out, encodeStringField(5, time.Now().Format(time.RFC3339))...)
	return out
}

// encodeCursorMessageId encodes a MessageId entry.
func encodeCursorMessageId(messageID string, role int) []byte {
	var out []byte
	out = append(out, encodeStringField(1, messageID)...)
	out = append(out, encodeVarintField(3, uint64(role))...)
	return out
}

// encodeCursorChatRequest encodes a StreamUnifiedChatWithToolsRequest for Cursor's API.
func encodeCursorChatRequest(model string, messages []cursorMessage) ([]byte, error) {
	if model == "" {
		return nil, errors.New("cursor proto: model is required")
	}

	convID := uuid.New().String()

	// Build inner Request
	var req []byte

	// Collect message IDs for the MessageId repeated field
	type msgRef struct {
		id   string
		role int
	}
	var msgRefs []msgRef

	// Field 1: repeated Message
	for _, msg := range messages {
		msgID := uuid.New().String()
		msgBytes := encodeCursorMessage(msg, msgID)
		req = append(req, encodeBytesField(1, msgBytes)...)
		msgRefs = append(msgRefs, msgRef{id: msgID, role: cursorRoleToInt(msg.Role)})
	}

	// Field 2: unknown (varint 1)
	req = append(req, encodeVarintField(2, 1)...)

	// Field 3: Instruction (empty)
	req = append(req, encodeBytesField(3, []byte{})...)

	// Field 4: unknown (varint 1)
	req = append(req, encodeVarintField(4, 1)...)

	// Field 5: Model
	req = append(req, encodeBytesField(5, encodeCursorModel(model))...)

	// Field 8: webTool (empty)
	req = append(req, encodeStringField(8, "")...)

	// Field 13: unknown (varint 1)
	req = append(req, encodeVarintField(13, 1)...)

	// Field 15: CursorSetting
	req = append(req, encodeBytesField(15, encodeCursorSetting())...)

	// Field 19: unknown (varint 1)
	req = append(req, encodeVarintField(19, 1)...)

	// Field 23: conversationId
	req = append(req, encodeStringField(23, convID)...)

	// Field 26: Metadata
	req = append(req, encodeBytesField(26, encodeCursorMetadata())...)

	// Field 27: unknown (varint 0)
	req = append(req, encodeVarintField(27, 0)...)

	// Field 30: repeated MessageId
	for _, ref := range msgRefs {
		req = append(req, encodeBytesField(30, encodeCursorMessageId(ref.id, ref.role))...)
	}

	// Field 35: largeContext (varint 0)
	req = append(req, encodeVarintField(35, 0)...)

	// Field 38: unknown (varint 0)
	req = append(req, encodeVarintField(38, 0)...)

	// Field 46: chatModeEnum (1)
	req = append(req, encodeVarintField(46, 1)...)

	// Field 47: empty string
	req = append(req, encodeStringField(47, "")...)

	// Field 48, 49, 51: varint 0
	req = append(req, encodeVarintField(48, 0)...)
	req = append(req, encodeVarintField(49, 0)...)
	req = append(req, encodeVarintField(51, 0)...)

	// Field 53: varint 1
	req = append(req, encodeVarintField(53, 1)...)

	// Field 54: chatMode "Ask"
	req = append(req, encodeStringField(54, "Ask")...)

	// Wrap inner Request in StreamUnifiedChatWithToolsRequest (field 1)
	outer := encodeBytesField(1, req)

	// Wrap in ConnectRPC envelope
	return encodeConnectEnvelope(outer), nil
}

// --- Protobuf decoding helpers ---

// decodeVarint decodes a varint from data starting at offset.
func decodeVarint(data []byte, offset int) (uint64, int, error) {
	if offset >= len(data) {
		return 0, 0, errors.New("cursor proto: varint decode: unexpected end of data")
	}
	val, n := binary.Uvarint(data[offset:])
	if n <= 0 {
		return 0, 0, errors.New("cursor proto: varint decode: invalid varint")
	}
	return val, n, nil
}

// skipField skips a protobuf field given its wire type, returning bytes consumed.
func skipField(data []byte, offset int, wireType int) (int, error) {
	switch wireType {
	case 0:
		_, n, err := decodeVarint(data, offset)
		return n, err
	case 1:
		if offset+8 > len(data) {
			return 0, errors.New("cursor proto: skip 64-bit: unexpected end")
		}
		return 8, nil
	case 2:
		length, n, err := decodeVarint(data, offset)
		if err != nil {
			return 0, err
		}
		if offset+n+int(length) > len(data) {
			return 0, errors.New("cursor proto: skip length-delimited: unexpected end")
		}
		return n + int(length), nil
	case 5:
		if offset+4 > len(data) {
			return 0, errors.New("cursor proto: skip 32-bit: unexpected end")
		}
		return 4, nil
	default:
		return 0, fmt.Errorf("cursor proto: unknown wire type %d", wireType)
	}
}

// extractStringField extracts the first occurrence of a string field from protobuf data.
func extractStringField(data []byte, targetField int) (string, bool) {
	offset := 0
	for offset < len(data) {
		tagVal, n, err := decodeVarint(data, offset)
		if err != nil {
			return "", false
		}
		offset += n
		fieldNum := int(tagVal >> 3)
		wireType := int(tagVal & 0x07)

		if wireType == 2 && fieldNum == targetField {
			length, ln, errLen := decodeVarint(data, offset)
			if errLen != nil {
				return "", false
			}
			offset += ln
			if offset+int(length) > len(data) {
				return "", false
			}
			return string(data[offset : offset+int(length)]), true
		}
		consumed, errSkip := skipField(data, offset, wireType)
		if errSkip != nil {
			return "", false
		}
		offset += consumed
	}
	return "", false
}

// extractBytesField extracts the first occurrence of a bytes/nested field.
func extractBytesField(data []byte, targetField int) ([]byte, bool) {
	offset := 0
	for offset < len(data) {
		tagVal, n, err := decodeVarint(data, offset)
		if err != nil {
			return nil, false
		}
		offset += n
		fieldNum := int(tagVal >> 3)
		wireType := int(tagVal & 0x07)

		if wireType == 2 && fieldNum == targetField {
			length, ln, errLen := decodeVarint(data, offset)
			if errLen != nil {
				return nil, false
			}
			offset += ln
			if offset+int(length) > len(data) {
				return nil, false
			}
			return data[offset : offset+int(length)], true
		}
		consumed, errSkip := skipField(data, offset, wireType)
		if errSkip != nil {
			return nil, false
		}
		offset += consumed
	}
	return nil, false
}

// decodeConnectEnvelope extracts the payload from a ConnectRPC envelope.
// Returns the payload bytes, total bytes consumed, and the flags byte.
func decodeConnectEnvelope(data []byte) ([]byte, int, error) {
	if len(data) < 5 {
		return nil, 0, errors.New("cursor proto: envelope too short")
	}
	length := binary.BigEndian.Uint32(data[1:5])
	if length > math.MaxInt32 {
		return nil, 0, errors.New("cursor proto: envelope length overflow")
	}
	total := 5 + int(length)
	if total > len(data) {
		return nil, 0, fmt.Errorf("cursor proto: envelope payload truncated (need %d, have %d)", total, len(data))
	}
	return data[5:total], total, nil
}

// decodeConnectEnvelopeFlags returns the flags byte of an envelope.
func decodeConnectEnvelopeFlags(data []byte) byte {
	if len(data) < 1 {
		return 0
	}
	return data[0]
}

// --- Response decoding ---
// Cursor's StreamUnifiedChatWithTools response envelopes contain:
//
//	message StreamUnifiedChatWithToolsResponse {
//	    ResponseWrapper wrapper = 2;  // nested
//	}
//	message ResponseWrapper {
//	    string text = 1;    // text content chunk
//	    // ... other fields (usage info at field 30, etc.)
//	}
//
// Text content is at: envelope payload -> field 2 (nested) -> field 1 (string)

// decodeCursorStreamChunk decodes a streaming protobuf envelope from Cursor
// and extracts the text content.
func decodeCursorStreamChunk(data []byte) (string, error) {
	// Check for trailers envelope (flags == 2)
	if len(data) >= 1 && data[0] == 2 {
		return "", nil
	}

	payload, _, err := decodeConnectEnvelope(data)
	if err != nil {
		return "", err
	}

	// Extract field 2 (nested ResponseWrapper)
	wrapper, ok := extractBytesField(payload, 2)
	if !ok {
		return "", nil
	}

	// Extract field 1 (text) from the wrapper
	text, ok := extractStringField(wrapper, 1)
	if !ok {
		return "", nil
	}
	return text, nil
}

// decodeCursorResponse decodes a full (non-streaming) protobuf response from Cursor.
func decodeCursorResponse(data []byte) (string, error) {
	return decodeCursorStreamChunk(data)
}
