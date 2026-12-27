package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func startNotifier(t *testing.T) chan map[string]any {
	t.Helper()
	got := make(chan map[string]any, 10)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		got <- m
	}))
	hostNotifier = &notifier{endpoint: s.URL, key: "k", after: 30 * time.Millisecond}
	startMatchmaker(t)
	t.Cleanup(func() {
		time.Sleep(60 * time.Millisecond) // 等定时器都触发完
		flush()
		s.Close()
	})
	return got
}

func wantNoPush(t *testing.T, got chan map[string]any) {
	t.Helper()
	select {
	case m := <-got:
		t.Fatalf("unexpected push: %v", m)
	case <-time.After(120 * time.Millisecond):
	}
}

func TestNotify_WhenSomeoneWaitsAlone(t *testing.T) {
	defer func(o *notifier) { hostNotifier = o }(hostNotifier)
	t.Run("pushes once", func(t *testing.T) {
		got := startNotifier(t)
		joinMood(t, "talk")
		select {
		case m := <-got:
			if m["device_key"] != "k" || m["url"] != siteURL || m["body"] != "TA 今晚想说说心事" {
				t.Fatalf("bad payload: %v", m)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no push")
		}
		skip(joinMood(t, "")) // 配上又分开、重新等:3 分钟内不再打扰
		wantNoPush(t, got)
	})
	t.Run("not when matched quickly", func(t *testing.T) {
		got := startNotifier(t)
		join(t, "", "")
		join(t, "", "")
		wantNoPush(t, got)
	})
	t.Run("not when they already left", func(t *testing.T) {
		got := startNotifier(t)
		leave(join(t, "", ""))
		wantNoPush(t, got)
	})
	t.Run("not when they switched away", func(t *testing.T) {
		got := startNotifier(t)
		matchbox <- mmMsg{kind: mmAway, c: join(t, "", "")}
		wantNoPush(t, got)
	})
}

func TestNotify_OffWithoutKey(t *testing.T) {
	if newNotifier("  ") != nil {
		t.Fatal("should be off without a key")
	}
}
