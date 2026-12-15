package qbittorrent

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// InfoHashFromTorrent extracts the lowercase hex SHA-1 info_hash from a
// bencoded .torrent file without external dependencies.
func InfoHashFromTorrent(data []byte) (string, error) {
	if len(data) == 0 || data[0] != 'd' {
		return "", fmt.Errorf("invalid torrent: expected bencoded dict")
	}
	pos := 1
	for pos < len(data) && data[pos] != 'e' {
		key, nextPos, err := readBencodeString(data, pos)
		if err != nil {
			return "", fmt.Errorf("parse torrent key: %w", err)
		}
		valStart := nextPos
		valEnd, err := skipBencodeValue(data, valStart)
		if err != nil {
			return "", fmt.Errorf("parse torrent value for %q: %w", key, err)
		}
		if key == "info" {
			sum := sha1.Sum(data[valStart:valEnd])
			return hex.EncodeToString(sum[:]), nil
		}
		pos = valEnd
	}
	return "", fmt.Errorf("invalid torrent: missing info dictionary")
}

// InfoHashFromMagnet extracts a 40-char lowercase hex info_hash from a magnet URI.
func InfoHashFromMagnet(magnet string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(magnet))
	if err != nil || !strings.EqualFold(u.Scheme, "magnet") {
		return "", fmt.Errorf("invalid magnet URI")
	}
	for _, xt := range u.Query()["xt"] {
		lower := strings.ToLower(strings.TrimSpace(xt))
		if !strings.HasPrefix(lower, "urn:btih:") {
			continue
		}
		raw := strings.TrimPrefix(lower, "urn:btih:")
		if len(raw) == 40 {
			if _, err := hex.DecodeString(raw); err == nil {
				return raw, nil
			}
		}
		if len(raw) == 32 {
			decoded, err := base32.StdEncoding.DecodeString(strings.ToUpper(raw))
			if err == nil && len(decoded) == 20 {
				return hex.EncodeToString(decoded), nil
			}
		}
	}
	return "", fmt.Errorf("magnet URI missing btih info_hash")
}

func readBencodeString(data []byte, pos int) (string, int, error) {
	colon := -1
	for i := pos; i < len(data); i++ {
		if data[i] == ':' {
			colon = i
			break
		}
		if data[i] < '0' || data[i] > '9' {
			return "", pos, fmt.Errorf("unexpected byte %q in string length at %d", data[i], i)
		}
	}
	if colon < 0 {
		return "", pos, fmt.Errorf("unterminated string length at %d", pos)
	}
	n, err := strconv.Atoi(string(data[pos:colon]))
	if err != nil || n < 0 {
		return "", pos, fmt.Errorf("invalid string length at %d", pos)
	}
	start := colon + 1
	end := start + n
	if end > len(data) {
		return "", pos, fmt.Errorf("string extends past EOF at %d", pos)
	}
	return string(data[start:end]), end, nil
}

func skipBencodeValue(data []byte, pos int) (int, error) {
	if pos >= len(data) {
		return pos, fmt.Errorf("unexpected EOF")
	}
	switch data[pos] {
	case 'i':
		end := pos + 1
		for end < len(data) && data[end] != 'e' {
			end++
		}
		if end >= len(data) {
			return pos, fmt.Errorf("unterminated integer at %d", pos)
		}
		return end + 1, nil
	case 'l':
		cur := pos + 1
		for cur < len(data) && data[cur] != 'e' {
			next, err := skipBencodeValue(data, cur)
			if err != nil {
				return pos, err
			}
			cur = next
		}
		if cur >= len(data) {
			return pos, fmt.Errorf("unterminated list at %d", pos)
		}
		return cur + 1, nil
	case 'd':
		cur := pos + 1
		for cur < len(data) && data[cur] != 'e' {
			_, next, err := readBencodeString(data, cur)
			if err != nil {
				return pos, err
			}
			afterVal, err := skipBencodeValue(data, next)
			if err != nil {
				return pos, err
			}
			cur = afterVal
		}
		if cur >= len(data) {
			return pos, fmt.Errorf("unterminated dict at %d", pos)
		}
		return cur + 1, nil
	default:
		if data[pos] >= '0' && data[pos] <= '9' {
			_, next, err := readBencodeString(data, pos)
			return next, err
		}
		return pos, fmt.Errorf("unexpected bencode token %q at %d", data[pos], pos)
	}
}
