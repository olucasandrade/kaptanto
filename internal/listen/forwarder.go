package listen

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Forwarder posts stream records to a local HTTP endpoint with retries,
// Stripe-style HMAC signatures, and idempotency headers.
type Forwarder struct {
	URL         string
	Secret      string
	Client      *http.Client
	Store       *Store
	MaxAttempts int
	Backoff     time.Duration
	OnResult    func(DeliveryRecord)
}

// Sign computes the X-Kaptanto-Signature header value.
func Sign(secret string, t int64, body []byte) string {
	if secret == "" {
		return ""
	}
	payload := strconv.FormatInt(t, 10) + "." + string(body)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	return fmt.Sprintf("t=%d,v1=%s", t, hex.EncodeToString(mac.Sum(nil)))
}

// Deliver forwards one record, retrying transient failures, and persists the result.
//
//nolint:gocyclo // retry/backoff/classification flow
func (f *Forwarder) Deliver(ctx context.Context, rec Record) DeliveryRecord {
	if f.Client == nil {
		f.Client = &http.Client{Timeout: 15 * time.Second}
	}
	if f.MaxAttempts <= 0 {
		f.MaxAttempts = 3
	}
	if f.Backoff <= 0 {
		f.Backoff = 200 * time.Millisecond
	}
	start := time.Now()
	dr := DeliveryRecord{URL: f.URL, RequestBody: rec.Raw, CreatedAt: start.UTC()}
	if rec.Event != nil {
		dr.EventID = rec.Event.ID.String()
		dr.Table = rec.Event.Table
		if rec.Event.Schema != "" {
			dr.Table = rec.Event.Schema + "." + rec.Event.Table
		}
		dr.Operation = string(rec.Event.Operation)
	}
	var lastErr error
	for attempt := 1; attempt <= f.MaxAttempts; attempt++ {
		dr.Attempts = attempt
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.URL, strings.NewReader(string(rec.Raw)))
		if err != nil {
			lastErr = err
			break
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "kaptanto-listen")
		if dr.EventID != "" {
			req.Header.Set("X-Kaptanto-Event-ID", dr.EventID)
		}
		if rec.Event != nil && rec.Event.IdempotencyKey != "" {
			req.Header.Set("X-Kaptanto-Idempotency-Key", rec.Event.IdempotencyKey)
		}
		if sig := Sign(f.Secret, time.Now().Unix(), rec.Raw); sig != "" {
			req.Header.Set("X-Kaptanto-Signature", sig)
		}
		resp, err := f.Client.Do(req)
		if err != nil {
			lastErr = err
			dr.Error = err.Error()
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			dr.StatusCode = resp.StatusCode
			dr.ResponseBody = strings.TrimSpace(string(body))
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				lastErr = nil
				dr.Error = ""
				dr.OK = true
				break
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			dr.Error = lastErr.Error()
			// Non-retryable client errors (except 408/429).
			if resp.StatusCode >= 300 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
				break
			}
		}
		if attempt < f.MaxAttempts {
			select {
			case <-ctx.Done():
				dr.Error = ctx.Err().Error()
				attempt = f.MaxAttempts
			case <-time.After(f.Backoff * time.Duration(1<<uint(attempt-1))):
			}
		}
	}
	dr.DurationMS = time.Since(start).Milliseconds()
	if lastErr != nil && !dr.OK {
		dr.Error = lastErr.Error()
	}
	if f.Store != nil {
		wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := f.Store.Write(wctx, &dr); err != nil {
			dr.Error = strings.TrimSpace(dr.Error + " (store: " + err.Error() + ")")
		}
		cancel()
	}
	if f.OnResult != nil {
		f.OnResult(dr)
	}
	return dr
}

// Replay re-sends a previously stored delivery's request body.
func (f *Forwarder) Replay(ctx context.Context, store *Store, id string) (DeliveryRecord, error) {
	old, err := store.Get(ctx, id)
	if err != nil {
		return DeliveryRecord{}, err
	}
	rec, err := ParseRecord(old.RequestBody)
	if err != nil {
		return DeliveryRecord{}, fmt.Errorf("stored delivery payload invalid: %w", err)
	}
	return f.Deliver(ctx, rec), nil
}
