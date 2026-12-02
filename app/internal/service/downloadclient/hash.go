package downloadclient

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// NormaliseHash lower-cases a torrent infohash and converts the 32-character
// base32 spelling into 40-character hex, so a hash taken from a site, a magnet
// link and a downloader's task list compare equal. An unrecognised value is
// returned trimmed and lower-cased so callers still get a stable comparison.
func NormaliseHash(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		return ""
	}
	if len(value) == 40 && isHex(value) {
		return value
	}
	if len(value) == 32 {
		if decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(value)); err == nil && len(decoded) == 20 {
			return hex.EncodeToString(decoded)
		}
	}
	return value
}

func isHex(value string) bool {
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// HashFromMagnet reads the btih value out of a magnet link.
func HashFromMagnet(magnet string) string {
	lower := strings.ToLower(strings.TrimSpace(magnet))
	if !strings.HasPrefix(lower, "magnet:") {
		return ""
	}
	idx := strings.Index(lower, "urn:btih:")
	if idx < 0 {
		return ""
	}
	value := lower[idx+len("urn:btih:"):]
	if end := strings.IndexAny(value, "&?#"); end >= 0 {
		value = value[:end]
	}
	return NormaliseHash(value)
}

// MagnetFromHash builds a minimal magnet link for a hash.
func MagnetFromHash(hash, title string) string {
	normalised := NormaliseHash(hash)
	if normalised == "" {
		return ""
	}
	magnet := "magnet:?xt=urn:btih:" + normalised
	if title != "" {
		magnet += "&dn=" + title
	}
	return magnet
}

// HashFromTorrent computes a torrent's infohash: the SHA-1 of the raw bencoded
// `info` dictionary. The bytes are not re-encoded — re-encoding would change the
// hash — so the decoder walks the original buffer and reports the span.
//
// The info value is located structurally, not by searching for "4:info": a
// tracker URL or file name can contain that literal, and hashing from there
// produced a hash the downloader would never report.
func HashFromTorrent(data []byte) (string, error) {
	if len(data) == 0 || data[0] != 'd' {
		return "", errors.New("不是有效的 torrent（缺少字典）")
	}
	idx := 1
	for idx < len(data) && data[idx] != 'e' {
		keyStart := idx
		keyEnd, err := bdecodeEnd(data, idx)
		if err != nil {
			return "", err
		}
		key := string(data[keyStart:keyEnd])
		idx = keyEnd
		if idx >= len(data) {
			return "", errors.New("bencode 截断")
		}
		valueStart := idx
		valueEnd, err := bdecodeEnd(data, idx)
		if err != nil {
			return "", err
		}
		if key == "4:info" {
			if data[valueStart] != 'd' {
				return "", errors.New("torrent 的 info 不是字典")
			}
			sum := sha1.Sum(data[valueStart:valueEnd])
			return hex.EncodeToString(sum[:]), nil
		}
		idx = valueEnd
	}
	return "", errors.New("torrent 缺少 info 字典")
}

// bdecodeEnd returns the index just past the bencoded value starting at start.
func bdecodeEnd(data []byte, start int) (int, error) {
	if start >= len(data) {
		return 0, errors.New("bencode 截断")
	}
	switch data[start] {
	case 'i':
		idx := start + 1
		for idx < len(data) && data[idx] != 'e' {
			idx++
		}
		if idx >= len(data) {
			return 0, errors.New("bencode 整数未结束")
		}
		return idx + 1, nil
	case 'l', 'd':
		idx := start + 1
		for idx < len(data) && data[idx] != 'e' {
			next, err := bdecodeEnd(data, idx)
			if err != nil {
				return 0, err
			}
			idx = next
		}
		if idx >= len(data) {
			return 0, errors.New("bencode 列表未结束")
		}
		return idx + 1, nil
	default:
		colon := start
		for colon < len(data) && data[colon] != ':' {
			if data[colon] < '0' || data[colon] > '9' {
				return 0, fmt.Errorf("bencode 长度非法于 %d", colon)
			}
			colon++
		}
		if colon >= len(data) {
			return 0, errors.New("bencode 字符串未结束")
		}
		length := 0
		for _, r := range data[start:colon] {
			length = length*10 + int(r-'0')
		}
		end := colon + 1 + length
		if end > len(data) {
			return 0, errors.New("bencode 字符串越界")
		}
		return end, nil
	}
}
