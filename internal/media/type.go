// Package media recognizes the binary formats used by the V2 media routes.
package media

import (
	"bytes"
	"encoding/binary"
)

// DetectType reads leading magic bytes. An empty result allows the caller to use a declared type.
func DetectType(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte("GIF8")):
		return "image/gif"
	case len(head) >= 12 && string(head[:4]) == "RIFF":
		switch string(head[8:12]) {
		case "WEBP":
			return "image/webp"
		case "WAVE":
			return "audio/wav"
		}
	case bytes.HasPrefix(head, []byte("%PDF")):
		return "application/pdf"
	case len(head) >= 12 && string(head[4:8]) == "ftyp":
		return isoType(head)
	case bytes.HasPrefix(head, []byte("\x1a\x45\xdf\xa3")):
		return "video/webm"
	case bytes.HasPrefix(head, []byte("ID3")):
		return "audio/mpeg"
	case len(head) >= 2 && head[0] == 0xff && head[1]&0xe0 == 0xe0:
		if head[1]&6 == 0 {
			return "audio/aac"
		}
		return "audio/mpeg"
	case bytes.HasPrefix(head, []byte("OggS")):
		return "audio/ogg"
	case bytes.HasPrefix(head, []byte("fLaC")):
		return "audio/flac"
	}
	return ""
}

func isoType(head []byte) string {
	switch string(head[8:12]) {
	case "avif", "avis":
		return "image/avif"
	case "mif1", "msf1":
		end := min(int64(binary.BigEndian.Uint32(head[:4])), int64(len(head)))
		for i := int64(16); i+4 <= end; i += 4 {
			if brand := string(head[i : i+4]); brand == "avif" || brand == "avis" {
				return "image/avif"
			}
		}
		return "image/heic"
	case "heic", "heix", "hevc", "hevx":
		return "image/heic"
	case "qt  ":
		return "video/quicktime"
	case "M4A ":
		return "audio/mp4"
	default:
		return "video/mp4"
	}
}
