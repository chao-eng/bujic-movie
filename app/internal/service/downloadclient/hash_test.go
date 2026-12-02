package downloadclient

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
)

// Torrents report a hash three ways: a 40-char hex infohash, a 32-char base32
// one (magnet links often use it), and the info dictionary inside a .torrent.
// All three must normalise to the same value, or a task the downloader did add
// looks missing and the grab reports a false failure.
func TestNormaliseHash(t *testing.T) {
	hexHash := "0123456789abcdef0123456789abcdef01234567"
	binary, err := hex.DecodeString(hexHash)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	base32Hash := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(binary))

	cases := map[string]string{
		hexHash:                  hexHash,
		strings.ToUpper(hexHash): hexHash,
		base32Hash:               hexHash,
		"  " + hexHash + " ":     hexHash,
		"":                       "",
	}
	for input, want := range cases {
		if got := NormaliseHash(input); got != want {
			t.Errorf("NormaliseHash(%q) = %q, want %q", input, got, want)
		}
	}
}

// A magnet carrying a base32 hash must resolve to the same hex hash a downloader
// lists, otherwise confirmation misses the task.
func TestHashFromMagnet(t *testing.T) {
	hexHash := "0123456789abcdef0123456789abcdef01234567"
	binary, _ := hex.DecodeString(hexHash)
	base32Hash := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(binary)

	cases := map[string]string{
		"magnet:?xt=urn:btih:" + hexHash + "&dn=x":            hexHash,
		"magnet:?xt=urn:btih:" + strings.ToUpper(base32Hash):  hexHash,
		"magnet:?xt=urn:btih:" + hexHash + "&tr=udp%3A%2F%2F": hexHash,
		"https://x/y.torrent":                                 "",
		"":                                                    "",
	}
	for input, want := range cases {
		if got := HashFromMagnet(input); got != want {
			t.Errorf("HashFromMagnet(%q) = %q, want %q", input, got, want)
		}
	}
}

// The infohash of a .torrent is the SHA-1 of its raw info dictionary. The bytes
// must not be re-encoded, which is the classic way this gets computed wrong.
//
// The announce URL here literally contains "4:info". A byte search for that
// marker would hash from inside the URL and produce a hash no downloader ever
// reports, so the fixture pins the structural parse.
func TestHashFromTorrent(t *testing.T) {
	announce := "http://tracker.example/4:info"
	info := "d6:lengthi1e4:name1:te"
	torrent := "d8:announce" + itoaLen(announce) + ":" + announce + "4:info" + info + "e"

	got, err := HashFromTorrent([]byte(torrent))
	if err != nil {
		t.Fatalf("HashFromTorrent: %v", err)
	}
	want := sha1.Sum([]byte(info))
	if got != hex.EncodeToString(want[:]) {
		t.Fatalf("hash = %q, want %q", got, hex.EncodeToString(want[:]))
	}

	if _, err := HashFromTorrent([]byte("<html>not a torrent</html>")); err == nil {
		t.Fatal("HTML must not yield a hash")
	}
	if _, err := HashFromTorrent([]byte("d8:announce3:abce")); err == nil {
		t.Fatal("a torrent without info must not yield a hash")
	}
}

func itoaLen(value string) string {
	return strconv.Itoa(len(value))
}

func TestMagnetFromHash(t *testing.T) {
	if got := MagnetFromHash("0123456789ABCDEF0123456789abcdef01234567", "t"); got != "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=t" {
		t.Errorf("magnet = %q", got)
	}
	if got := MagnetFromHash("", "t"); got != "" {
		t.Errorf("empty hash must yield no magnet, got %q", got)
	}
}
