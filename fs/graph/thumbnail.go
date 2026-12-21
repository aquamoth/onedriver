package graph

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

// GetItemThumbnail is best effort. Use the existing token only, leaving
// refresh, retries and network state to foreground Graph operations.
func GetItemThumbnail(ctx context.Context, id string, auth *Auth) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, GraphURL+IDPath(id)+"/thumbnails/0/c512x512/content", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "bearer "+auth.Token())
	client := http.Client{Transport: sharedTransport(), Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == 429 || resp.StatusCode == 503 {
			until := time.Now().Add(retryAfter(resp, 0)).UnixNano()
			if until > throttledUntil.Load() {
				throttledUntil.Store(until)
			}
		}
		return nil, fmt.Errorf("thumbnail HTTP %d", resp.StatusCode)
	}
	const limit = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if len(data) > limit {
		return nil, fmt.Errorf("thumbnail exceeds %d bytes", limit)
	}
	return data, err
}
