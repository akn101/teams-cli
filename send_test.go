package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fossteams/teams-api/pkg/csa"
)

const sample = "Hi, it's A & B <x>:\n\n• Spend: HK$1,000 \"net\"\n• Next\n\n🌙 Bye"

func TestBodyRoundTrip(t *testing.T) {
	h := bodyHTML(sample)
	if strings.Contains(h, "<x>") || !strings.Contains(h, "A &amp; B") || !strings.Contains(h, "HK$1,000") {
		t.Fatal(h)
	}
	q := replyQuote(csa.ChatMessage{Id: "1", From: "https://h/contacts/8:orgid:u", ImDisplayName: "S", Content: "<p>a &amp; <b>b</b></p>"})
	if !strings.Contains(q, `itemid="8:orgid:u"`) || !strings.Contains(q, "a &amp; b") {
		t.Fatal(q)
	}
	if got := messageText(q + h); got != sample {
		t.Fatalf("%q", got)
	}
}

func TestCheckSendable(t *testing.T) {
	old := csa.ChatMessage{Id: "1", Content: "<p>old</p>"}
	if checkSendable([]csa.ChatMessage{old}, sample, "1") != nil {
		t.Fatal("should be allowed")
	}
	if checkSendable([]csa.ChatMessage{old}, sample, "0") == nil || checkSendable(nil, sample, "1") == nil {
		t.Fatal("should be refused")
	}
	if checkSendable([]csa.ChatMessage{{Id: "1", Content: bodyHTML(sample)}}, sample, "1") == nil {
		t.Fatal("duplicate should be refused")
	}
}

func TestPostOnceNeverRetries(t *testing.T) {
	for _, code := range []int{201, 307, 401, 429, 500} {
		calls := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Location", "/again")
			w.WriteHeader(code)
		}))
		req, _ := http.NewRequest(http.MethodPost, s.URL, strings.NewReader("{}"))
		err := postOnce(io.Discard, req)
		s.Close()
		if calls != 1 || (err == nil) != (code == 201) {
			t.Fatalf("code %d: %d calls, err %v", code, calls, err)
		}
	}
}
