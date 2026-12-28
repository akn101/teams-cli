package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	teams_api "github.com/fossteams/teams-api"
	"github.com/fossteams/teams-api/pkg/csa"
)

const sendUsage = `Usage: teams-cli send --to <conversation id> --body-file <file> [--reply-to <message id>]
                      [--token-dir <dir>] [--post --expect-last <message id>]

Without --post nothing is sent: the target and exact body are printed.
With --post the message is sent once and never retried. It is refused if the
newest message is not --expect-last, or if the same text is already there.
`

// sendTimeout bounds the reads and the single post together.
const sendTimeout = 2 * time.Minute

type outgoingMessage struct {
	Content         string `json:"content"`
	MessageType     string `json:"messagetype"`
	ContentType     string `json:"contenttype"`
	ClientMessageID string `json:"clientmessageid"`
	DisplayName     string `json:"imdisplayname"`
}

var (
	quoteRe = regexp.MustCompile(`(?is)<blockquote.*?</blockquote>`)
	breakRe = regexp.MustCompile(`(?i)</p>|</div>|<br\s*/?>`)
	tagRe   = regexp.MustCompile(`(?s)<[^>]*>`)
)

// bodyHTML writes one paragraph per line, with every special character escaped.
func bodyHTML(text string) string {
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			b.WriteString("<p>&nbsp;</p>")
			continue
		}
		b.WriteString("<p>" + html.EscapeString(line) + "</p>")
	}
	return b.String()
}

// messageText turns a message's HTML back into text, leaving out a reply quote.
func messageText(content string) string {
	s := quoteRe.ReplaceAllString(content, "")
	s = strings.NewReplacer("\r", "", "\n", "").Replace(s)
	s = breakRe.ReplaceAllString(s, "\n")
	s = html.UnescapeString(tagRe.ReplaceAllString(s, ""))
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(strings.ReplaceAll(lines[i], "\u00a0", " "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func replyQuote(m csa.ChatMessage) string {
	preview := []rune(strings.Join(strings.Fields(messageText(m.Content)), " "))
	if len(preview) > 200 {
		preview = append(preview[:199], '…')
	}
	mri := m.From[strings.LastIndex(m.From, "/")+1:]
	id := html.EscapeString(m.Id)
	return fmt.Sprintf(`<blockquote itemscope itemtype="http://schema.skype.com/Reply" itemid="%s"><strong itemprop="mri" itemid="%s">%s</strong><span itemprop="time" itemid="%s"></span><p itemprop="preview">%s</p></blockquote>`,
		id, html.EscapeString(mri), html.EscapeString(m.ImDisplayName), id, html.EscapeString(string(preview)))
}

// checkSendable refuses a send if the conversation moved on or has the text.
func checkSendable(messages []csa.ChatMessage, text, expectLast string) error {
	if len(messages) == 0 {
		return errors.New("no messages could be read, so duplicates cannot be ruled out")
	}
	for _, m := range messages {
		if messageText(m.Content) == text {
			return fmt.Errorf("the same text is already there (message %s)", m.Id)
		}
	}
	if last := messages[len(messages)-1].Id; last != expectLast {
		return fmt.Errorf("the newest message is %s, not %s", last, expectLast)
	}
	return nil
}

func runSend(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, sendUsage) }
	to := fs.String("to", "", "")
	bodyFile := fs.String("body-file", "", "")
	replyTo := fs.String("reply-to", "", "")
	tokenDir := fs.String("token-dir", "", "")
	post := fs.Bool("post", false, "")
	expectLast := fs.String("expect-last", "", "")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if *to == "" || *bodyFile == "" || fs.NArg() > 0 {
		return errors.New("--to and --body-file are required\n" + sendUsage)
	}
	if *post && *expectLast == "" {
		return errors.New("--post needs --expect-last")
	}
	raw, err := os.ReadFile(*bodyFile)
	if err != nil {
		return err
	}
	text := strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
	if text == "" {
		return errors.New("the message is empty")
	}

	if err := applyTokenDirToEnv(*tokenDir); err != nil {
		return err
	}
	client, err := teams_api.New()
	if err != nil {
		return err
	}
	me, err := client.GetMe()
	if err != nil {
		return err
	}
	conversations, err := client.GetConversations()
	if err != nil {
		return err
	}
	title := ""
	found := false
	for _, chat := range conversations.Chats {
		if chat.Id == *to {
			title, found = resolveChatTitle(chat, me.Mri, me.DisplayName), true
		}
	}
	if !found {
		return fmt.Errorf("conversation %s is not in this account's chats", *to)
	}

	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	state := &AppState{
		TeamsState:   TeamsState{teamsClient: client},
		messageLimit: defaultMessageLimit,
		httpClient:   newMessageHTTPClient(),
	}
	messages, err := state.fetchMessages(ctx, ConversationTarget{ID: *to, Title: title})
	if err != nil {
		return err
	}

	content := bodyHTML(text)
	fmt.Fprintf(out, "Time:    %s\nAccount: %s\nTo:      %s (%s)\n", time.Now().UTC().Format(time.RFC3339), me.DisplayName, title, *to)
	if *replyTo != "" {
		quoted := false
		for _, m := range messages {
			if m.Id == *replyTo {
				content, quoted = replyQuote(m)+content, true
				fmt.Fprintf(out, "Reply:   %s, %s, message %s\n", m.ImDisplayName, time.Time(m.ComposeTime).UTC().Format(time.RFC3339), m.Id)
			}
		}
		if !quoted {
			return fmt.Errorf("message %s to reply to was not found", *replyTo)
		}
	}
	if messageText(content) != text {
		return errors.New("the built message does not read back as the same text")
	}
	fmt.Fprintf(out, "Newest:  %s\nBody:\n%s\n\nHTML:\n%s\n\n", messages[len(messages)-1].Id, text, content)
	if err := checkSendable(messages, text, *expectLast); err != nil {
		if *post {
			return fmt.Errorf("not sent: %w", err)
		}
		fmt.Fprintf(out, "Check:   %v\n", err)
	}
	if !*post {
		fmt.Fprintln(out, "DRY RUN: nothing was sent.")
		return nil
	}

	n, err := rand.Int(rand.Reader, big.NewInt(9e18))
	if err != nil {
		return err
	}
	payload, err := json.Marshal(outgoingMessage{content, "RichText/Html", "text", n.String(), me.DisplayName})
	if err != nil {
		return err
	}
	endpoint := csa.MessagesHost + "v1/users/ME/conversations/" + url.QueryEscape(*to) + "/messages"
	req, err := client.ChatSvc().AuthenticatedRequest(http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return postOnce(out, req.WithContext(ctx))
}

// postOnce makes a single attempt: no retry, and no following of redirects.
func postOnce(out io.Writer, req *http.Request) error {
	client := newMessageHTTPClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("UNCLEAR, check the conversation before trying again: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("rejected: %s %s", resp.Status, body)
	}
	fmt.Fprintf(out, "ACCEPTED: %s %s\n", resp.Status, body)
	return nil
}
