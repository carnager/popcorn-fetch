package engine

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

func TestSignedWebhook(t *testing.T) {
	t.Setenv("POPCORN_WEBHOOK_SECRET", "secret")
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte("delivery\n{}"))
	sig := hex.EncodeToString(mac.Sum(nil))
	stamp := time.Now().UTC().Format(time.RFC3339)
	if !verifyWebhook("delivery", sig, []byte("{}"), stamp) || verifyWebhook("delivery", sig, []byte("changed"), stamp) || verifyWebhook("delivery", sig, []byte("{}"), "2000-01-01T00:00:00Z") || verifyWebhook("delivery", "", []byte("{}"), stamp) {
		t.Fatal("signature check")
	}
	e := &Engine{}
	if e.duplicateWebhook("id") || !e.duplicateWebhook("id") || e.duplicateWebhook("another") {
		t.Fatal("webhook replay")
	}
}
