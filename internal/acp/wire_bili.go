package acp

import "regexp"

// This file ports kernel/src/wire/bili-message.ts. The TS interface adds
// optional sidecar fields to CoreMessage; Go carries them as concrete fields
// on CoreMessage (types.go), so BiliMessage is an alias and the two message
// views are interchangeable.
type BiliMessage = CoreMessage

// ToCoreMessages mirrors toCoreMessages; the sidecar fields ride along because
// they are part of the same struct.
func ToCoreMessages(messages []BiliMessage) []CoreMessage {
	return messages
}

// dataURLPattern mirrors /^data:([^;,]+)(?:;base64)?,(.+)$/i.
var dataURLPattern = regexp.MustCompile(`(?i)^data:([^;,]+)(?:;base64)?,(.+)$`)

// ParseDataURL decodes a base64 data URL into media type + data, mirroring
// parseDataUrl. ok is false when the input is not a recognized data URL.
func ParseDataURL(url string) (mediaType string, base64Data string, ok bool) {
	match := dataURLPattern.FindStringSubmatch(url)
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}
