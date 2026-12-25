package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"
)

// notify tells the configured chats how a run ended. That a message could not be
// sent is logged and does not make a good backup a failed one.
func (b *Backup) notify(what string, result error) {
	n := b.cfg.Notify
	outcome := "success"
	host, _ := os.Hostname()
	text := fmt.Sprintf("%s on %s: ok", what, host)
	if result != nil {
		outcome = "failure"
		text = fmt.Sprintf("%s on %s FAILED\n%v", what, host, result)
	}
	if len(n.On) > 0 && !slices.Contains(n.On, outcome) {
		return
	}
	// Its own time limit: the run may have failed because it was cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if n.SlackWebhook != "" {
		if _, err := post(ctx, n.SlackWebhook, map[string]any{"text": text}); err != nil {
			b.log.Printf("slack: %v", err)
		}
	}
	if n.DingTalkWebhook != "" {
		if err := dingtalk(ctx, n, text, time.Now()); err != nil {
			b.log.Printf("dingtalk: %v", err)
		}
	}
}

func dingtalk(ctx context.Context, n NotifyConfig, text string, now time.Time) error {
	target := n.DingTalkWebhook
	if n.DingTalkSecret != "" {
		stamp := strconv.FormatInt(now.UnixMilli(), 10)
		mac := hmac.New(sha256.New, []byte(n.DingTalkSecret))
		mac.Write([]byte(stamp + "\n" + n.DingTalkSecret))
		target += "&timestamp=" + stamp + "&sign=" + url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	body, err := post(ctx, target, map[string]any{"msgtype": "text", "text": map[string]string{"content": text}})
	if err != nil {
		return err
	}
	// DingTalk answers 200 to a message it refuses.
	var answer struct {
		Code    int    `json:"errcode"`
		Message string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return fmt.Errorf("unexpected answer: %w", err)
	}
	if answer.Code != 0 {
		return fmt.Errorf("refused: %d %s", answer.Code, answer.Message)
	}
	return nil
}

func post(ctx context.Context, target string, message any) ([]byte, error) {
	payload, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("the webhook address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		// url.Error repeats the address, and the address of a webhook is its password.
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("answered %s", res.Status)
	}
	return body, err
}
