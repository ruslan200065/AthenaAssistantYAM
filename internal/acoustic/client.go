package acoustic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Run polls the configured core. Audio is sent only for an assigned test.
func Run(ctx context.Context, config func() (string, string), capture func(context.Context, int, func() error) ([]byte, error)) {
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var last string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			base, token := config()
			if base == "" || token == "" {
				continue
			}
			request := func(c context.Context, method, suffix string, body []byte) (*http.Response, error) {
				req, err := http.NewRequestWithContext(c, method, strings.TrimSuffix(strings.TrimRight(base, "/"), "/api")+"/api/device/acoustic-calibration"+suffix, bytes.NewReader(body))
				if err != nil {
					return nil, err
				}
				req.Header.Set("X-Device-Token", token)
				return client.Do(req)
			}
			post := func(c context.Context, suffix string, body []byte) error {
				res, err := request(c, http.MethodPost, suffix, body)
				if err != nil {
					return err
				}
				defer res.Body.Close()
				_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
				if res.StatusCode != http.StatusOK {
					return fmt.Errorf("calibration HTTP %d", res.StatusCode)
				}
				return nil
			}
			res, err := request(ctx, http.MethodGet, "", nil)
			if err != nil {
				continue
			}
			var task struct {
				ID      string `json:"id"`
				Seconds int    `json:"seconds"`
			}
			err = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&task)
			res.Body.Close()
			if res.StatusCode != http.StatusOK || err != nil || len(task.ID) != 32 || task.ID == last || task.Seconds < 10 || task.Seconds > 30 {
				continue
			}
			last = task.ID
			c, cancel := context.WithTimeout(ctx, time.Duration(task.Seconds+5)*time.Second)
			pcm, err := capture(c, task.Seconds, func() error { return post(c, "/"+task.ID+"/ready", nil) })
			cancel()
			if err == nil && len(pcm) == task.Seconds*32000 {
				_ = post(ctx, "/"+task.ID+"/pcm", pcm)
			}
		}
	}
}
