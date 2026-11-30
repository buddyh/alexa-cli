package api

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	ukPrivacyURL        = "https://www.amazon.co.uk/alexa-privacy/apd/rvh"
	ukHistoryURL        = "https://www.amazon.co.uk/alexa-privacy/apd/rah/alexa-history-records-v2"
	alexaAccessTokenURL = "https://api.amazon.com/auth/token"
	ukPrivacyUA         = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/142.0.0.0 Safari/537.36"
)

var (
	privacyMeta = regexp.MustCompile(`(?is)<meta\b[^>]*>`)
	privacyAttr = regexp.MustCompile(`(?i)([\w:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>"'=]+))`)
)

type ukHistorySession struct {
	client        *http.Client
	cookies       []*http.Cookie
	activityToken string
	accessToken   string
}

// GetVoiceHistory is the on-demand CLI path. Keep the legacy poller API
// separate so installing this build doesn't change any background collection.
func (c *Client) GetVoiceHistory(start, end int64) ([]HistoryRecord, error) {
	if c.localDomain() != "amazon.co.uk" {
		if _, err := c.GetDevices(); err != nil {
			return nil, err
		}
		return c.GetCustomerHistoryRecords(start, end)
	}
	if start >= end {
		return nil, fmt.Errorf("invalid UK Alexa history time window")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	session, err := c.newUKHistorySession(ctx)
	if err != nil {
		return nil, err
	}
	return session.lookup(ctx, start, end)
}

func (c *Client) newUKHistorySession(ctx context.Context) (*ukHistorySession, error) {
	client := &http.Client{
		Transport:     c.httpClient.Transport,
		Timeout:       c.httpClient.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	cookies, err := fetchUKCookies(ctx, client, c.refreshToken)
	if err != nil {
		return nil, err
	}
	s := &ukHistorySession{client: client, cookies: cookies}
	req, err := s.request(ctx, http.MethodGet, ukPrivacyURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	body, err := s.fetch(req, "UK Alexa Privacy page", 2<<20)
	if err != nil {
		return nil, err
	}
	s.activityToken = pageActivityToken(string(body))
	if s.activityToken == "" {
		return nil, fmt.Errorf("UK Alexa Privacy page did not supply an activity token")
	}
	form := url.Values{
		"requested_token_type": {"access_token"},
		"source_token_type":    {"refresh_token"},
		"source_token":         {c.refreshToken},
		"app_name":             {"Amazon Alexa"},
		"app_version":          {"2.2.696573.0"},
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, alexaAccessTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("x-amzn-identity-auth-domain", "api.amazon.com")
	req.Header.Set("Accept", "application/json")
	body, err = s.fetch(req, "Alexa access token exchange", 64<<10)
	if err != nil {
		return nil, err
	}
	var auth struct {
		Token string `json:"access_token"`
	}
	if json.Unmarshal(body, &auth) != nil || !validHistoryToken(auth.Token) {
		return nil, fmt.Errorf("Alexa access token exchange did not supply a usable token")
	}
	s.accessToken = auth.Token
	return s, nil
}

func validHistoryToken(s string) bool {
	return s != "" && len(s) <= 8192 && strings.IndexFunc(s, func(r rune) bool {
		return r < 33 || r > 126
	}) < 0
}

func pageActivityToken(page string) string {
	var token string
	for _, tag := range privacyMeta.FindAllString(page, -1) {
		var name, content string
		for _, attr := range privacyAttr.FindAllStringSubmatch(tag, -1) {
			value := html.UnescapeString(attr[2] + attr[3] + attr[4])
			switch strings.ToLower(attr[1]) {
			case "name":
				name = value
			case "content":
				content = value
			}
		}
		if strings.EqualFold(name, "csrf-token") && validHistoryToken(content) {
			if token != "" && token != content {
				return "" // ambiguous, never substitute the command token
			}
			token = content
		}
	}
	return token
}

func (s *ukHistorySession) request(ctx context.Context, method, endpoint string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	for _, cookie := range s.cookies {
		req.AddCookie(cookie)
	}
	req.Header.Set("User-Agent", ukPrivacyUA)
	req.Header.Set("Accept-Language", "en-GB,en;q=0.9")
	return req, nil
}

func (s *ukHistorySession) fetch(req *http.Request, purpose string, limit int64) ([]byte, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s request failed: %w", purpose, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", purpose, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: unreadable or oversized response", purpose)
	}
	return body, nil
}

func (s *ukHistorySession) lookup(ctx context.Context, start, end int64) ([]HistoryRecord, error) {
	query := url.Values{"startTime": {strconv.FormatInt(start, 10)}, "endTime": {strconv.FormatInt(end, 10)}}
	req, err := s.request(ctx, http.MethodPost, ukHistoryURL+"?"+query.Encode(),
		strings.NewReader(`{"previousRequestToken":null}`))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.accessToken)
	req.Header.Set("anti-csrftoken-a2z", s.activityToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	body, err := s.fetch(req, "UK Alexa history", 8<<20)
	if err != nil {
		return nil, err
	}
	return parseUKHistory(body, start, end)
}

func parseUKHistory(body []byte, start, end int64) ([]HistoryRecord, error) {
	var data struct {
		Records []struct {
			RecordKey     string
			Timestamp     json.RawMessage
			DeviceInfo    json.RawMessage
			UtteranceType string
			Title         string
			SubTitle      string
		} `json:"alexaHistoryRecords"`
	}
	if json.Unmarshal(body, &data) != nil || data.Records == nil {
		return nil, fmt.Errorf("UK Alexa history returned an unexpected response")
	}
	records := make([]HistoryRecord, 0, len(data.Records))
	type historyDevice struct {
		Serial string `json:"deviceSerialNumber"`
	}
	for _, row := range data.Records {
		switch row.UtteranceType {
		case "ASR_TIMEOUT", "DEVICE_ARBITRATION", "NO_EXPRESSED_INTENT", "WAKE_WORD_ONLY":
			continue
		}
		when, err := strconv.ParseInt(strings.Trim(string(row.Timestamp), "\""), 10, 64)
		if err != nil || when < start || when > end {
			continue
		}
		var device historyDevice
		if json.Unmarshal(row.DeviceInfo, &device) != nil {
			var devices []historyDevice
			if json.Unmarshal(row.DeviceInfo, &devices) != nil || len(devices) != 1 {
				continue
			}
			device = devices[0]
		}
		if device.Serial == "" || (row.Title == "" && row.SubTitle == "") {
			continue
		}
		records = append(records, HistoryRecord{
			RecordKey: row.RecordKey, Timestamp: when, Device: device.Serial,
			CustomerUtterance: row.Title, AlexaResponse: row.SubTitle,
		})
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].Timestamp > records[j].Timestamp })
	return records, nil
}

func normalizedUtterance(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}), " ")
}

func (c *Client) askUK(device *Device, question string, timeout time.Duration) (string, error) {
	want := normalizedUtterance(question)
	if device == nil || device.SerialNumber == "" || want == "" || timeout <= 0 {
		return "", fmt.Errorf("a device, question, and positive reply timeout are required")
	}
	preflight, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	session, err := c.newUKHistorySession(preflight)
	cancel()
	if err != nil {
		return "", fmt.Errorf("no command sent; UK Alexa history unavailable: %w", err)
	}
	start := time.Now().UnixMilli()
	if err := c.SequenceCommand(device, "textcommand:"+question); err != nil {
		return "", fmt.Errorf("failed to send command: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("Amazon accepted the command, but no matching text reply arrived before timeout")
		case <-timer.C:
			records, err := session.lookup(ctx, start, time.Now().UnixMilli())
			if err != nil {
				return "", fmt.Errorf("Amazon accepted the command, but UK reply lookup failed: %w", err)
			}
			for _, record := range records {
				if record.Device == device.SerialNumber && normalizedUtterance(record.CustomerUtterance) == want &&
					strings.TrimSpace(record.AlexaResponse) != "" {
					return record.AlexaResponse, nil
				}
			}
		}
	}
}
