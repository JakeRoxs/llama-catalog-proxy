package benchmark

import (
	"crypto/sha256"
	"encoding/binary"
	"io"
)

// workloadInputDigest fingerprints the generated workload input of one sample:
// the exact chat message list sent in that sample's first request. Later
// tool round-trip messages are model output, not workload input, and are
// excluded. This is a content-only fingerprint, not an identity-bearing
// workload/version identifier. It is deterministic for safe reproduction; it
// is not cryptographic attestation and does not prove the applied inference
// configuration.
//
// Canonical encoding hashed (little-endian uint32 length prefixes followed by
// raw UTF-8 bytes, no separators, no trailing bytes):
//
//	uint32le messageCount
//	for each message in send order:
//	    uint32le len(role)        role
//	    uint32le len(content)     content
//	    uint32le len(toolCallId)  toolCallId
//	    uint32le toolCallCount
//	    for each tool call:
//	        uint32le len(id)         id
//	        uint32le len(type)        type
//	        uint32le len(name)        name
//	        uint32le len(arguments)  arguments
//
// The result is the lowercase hex SHA-256 of those bytes. The digest input is
// bounded by the run's chat request size limit; message content and image bytes
// are prompt material and never persisted beyond their digest.
func workloadInputDigest(messages []chatMessage) string {
	hasher := sha256.New()
	writeDigestUint32(hasher, uint32(len(messages)))
	for _, message := range messages {
		writeDigestString(hasher, message.Role)
		writeDigestString(hasher, message.Content)
		writeDigestString(hasher, message.ToolCallID)
		writeDigestUint32(hasher, uint32(len(message.ToolCalls)))
		for _, call := range message.ToolCalls {
			writeDigestString(hasher, call.ID)
			writeDigestString(hasher, call.Type)
			writeDigestString(hasher, call.Function.Name)
			writeDigestString(hasher, call.Function.Arguments)
		}
		// Keep the historical text-only digest encoding stable. Image fields
		// are appended only for messages that actually contain media.
		if len(message.Images) > 0 {
			writeDigestUint32(hasher, uint32(len(message.Images)))
			for _, image := range message.Images {
				writeDigestString(hasher, image.MIMEType)
				writeDigestUint32(hasher, uint32(len(image.Data)))
				_, _ = hasher.Write(image.Data)
			}
		}
	}
	return hexEncodeDigest(hasher.Sum(nil))
}

func writeDigestUint32(writer io.Writer, value uint32) {
	var buffer [4]byte
	binary.LittleEndian.PutUint32(buffer[:], value)
	_, _ = writer.Write(buffer[:])
}

func writeDigestString(writer io.Writer, value string) {
	writeDigestUint32(writer, uint32(len(value)))
	_, _ = io.WriteString(writer, value)
}

// validInputDigest reports whether value is a 64-character lowercase hex
// SHA-256 digest. Empty values are accepted so reports written before the
// digest field existed remain valid; new runs always populate it.
func validInputDigest(value string) bool {
	if value == "" {
		return true
	}
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func hexEncodeDigest(sum []byte) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 2*len(sum))
	for i, b := range sum {
		out[2*i] = hexDigits[b>>4]
		out[2*i+1] = hexDigits[b&0x0f]
	}
	return string(out)
}
