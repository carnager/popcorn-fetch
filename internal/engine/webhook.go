package engine

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"time"
)

func verifyWebhook(id, signature string, body []byte, timestamp string) bool {
	key := os.Getenv("POPCORN_WEBHOOK_SECRET")
	if key == "" {
		return true
	}
	stamp, err := time.Parse(time.RFC3339, timestamp)
	if err != nil || id == "" || time.Since(stamp) > 5*time.Minute || time.Until(stamp) > 5*time.Minute {
		return false
	}
	sig, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintln(mac, id)
	mac.Write(body)
	return hmac.Equal(sig, mac.Sum(nil))
}

// A bounded in-memory window covers the three delivery attempts. The
// transfer state and periodic wanted poll remain authoritative on restart.
func (e *Engine) duplicateWebhook(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.webhooks == nil {
		e.webhooks = map[string]time.Time{}
	}
	now := time.Now()
	if now.Before(e.webhooks[id]) {
		return true
	}
	if len(e.webhooks) >= 4096 {
		var oldest string
		for k, expiry := range e.webhooks {
			if !now.Before(expiry) {
				delete(e.webhooks, k)
				continue
			}
			if oldest == "" || expiry.Before(e.webhooks[oldest]) {
				oldest = k
			}
		}
		if len(e.webhooks) >= 4096 {
			delete(e.webhooks, oldest)
		}
	}
	e.webhooks[id] = now.Add(10 * time.Minute)
	return false
}
