package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// 有人等着却没人陪时,推送到站长的手机(Bark)。只说「有人来了」,不含 IP 或任何标识。
// 通过环境变量 BARK_KEY 开启;它相当于密码,只能放在 fly secrets 里,不能提交到仓库。

const (
	notifyAfter = 5 * time.Second // 等满这么久还没配上才通知,免得打扰
	notifyEvery = 3 * time.Minute // 最多这么久一条
	siteURL     = "https://yehua-treehole.fly.dev"
)

type notifier struct {
	endpoint string
	key      string
	after    time.Duration
	last     time.Time // 仅 matchmaker 访问
}

var hostNotifier = newNotifier(os.Getenv("BARK_KEY"))

// newNotifier 没有 key 时返回 nil,表示不通知。
func newNotifier(key string) *notifier {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	return &notifier{endpoint: "https://api.day.app/push", key: key, after: notifyAfter}
}

// waiting 由 matchmaker 调用;发送在独立 goroutine 里,不会拖住配对。
func (n *notifier) waiting(c *Client) {
	if time.Since(n.last) < notifyEvery {
		return
	}
	n.last = time.Now()
	body := "点开去陪 TA 坐一会儿"
	switch c.mood {
	case "talk":
		body = "TA 今晚想说说心事"
	case "listen":
		body = "TA 今晚想听人说说"
	}
	if c.seeking != "" {
		body += "(TA 设了性别要求,你可能要先在设置里选好)"
	}
	go func() {
		if err := n.send("有人坐下来了", body); err != nil {
			log.Printf("[通知] 发送失败: %v", err)
			return
		}
		log.Println("[通知] 已推送给站长")
	}()
}

func (n *notifier) send(title, body string) error {
	payload, err := json.Marshal(map[string]any{
		"device_key": n.key,
		"title":      title,
		"body":       body,
		"url":        siteURL,
		"group":      "夜话",
		"ttl":        600, // 10 分钟后自动消失:人多半已经走了
	})
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(n.endpoint, "application/json; charset=utf-8", bytes.NewReader(payload))
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Bark 返回 %s,请检查 BARK_KEY", resp.Status)
	}
	return nil
}
