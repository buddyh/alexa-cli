package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	ukAlexaURL    = "https://alexa.amazon.co.uk"
	ukCookieURL   = "https://www.amazon.co.uk/ap/exchangetoken/cookies"
	ukCookieScope = ".amazon.co.uk"
	ukWebView     = "AmazonWebView/Amazon Alexa/2.2.651540.0/iOS/18.3.1/iPhone"
)

// UK commands need UK-scoped cookies and a CSRF cookie from the command host.
// Keep the regional session separate from the base sign-in and don't follow
// redirects or replay the command with a different host/token.
func (c *Client) sendUKSequence(payload map[string]interface{}) error {
	client := &http.Client{
		Transport:     c.httpClient.Transport,
		Timeout:       c.httpClient.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	cookies, err := fetchUKCommandCookies(client, c.refreshToken)
	if err != nil {
		return err
	}

	language, err := newUKCommandRequest(http.MethodGet, "/api/language", nil, cookies)
	if err != nil {
		return err
	}
	resp, err := client.Do(language)
	if err != nil {
		return fmt.Errorf("UK Alexa command CSRF request: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("UK Alexa command CSRF: HTTP %d", resp.StatusCode)
	}
	csrf := ""
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "csrf" && cookie.Value != "" && cookie.Valid() == nil {
			if csrf != "" && csrf != cookie.Value {
				return fmt.Errorf("UK Alexa command host returned conflicting CSRF cookies")
			}
			csrf = cookie.Value
		}
	}
	if csrf == "" {
		return fmt.Errorf("UK Alexa command host did not return a CSRF cookie")
	}
	cookies = append(cookies, &http.Cookie{Name: "csrf", Value: csrf})

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := newUKCommandRequest(http.MethodPost, "/api/behaviors/preview", bytes.NewReader(body), cookies)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("csrf", csrf)
	resp, err = client.Do(req)
	if err != nil {
		return fmt.Errorf("UK Alexa command request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("UK Alexa command: HTTP %d", resp.StatusCode)
	}
	return nil
}

func fetchUKCommandCookies(client *http.Client, refreshToken string) ([]*http.Cookie, error) {
	return fetchUKCookies(context.Background(), client, refreshToken)
}

func fetchUKCookies(ctx context.Context, client *http.Client, refreshToken string) ([]*http.Cookie, error) {
	form := url.Values{
		"app_name":             {"Amazon Alexa"},
		"app_version":          {"2.2.651540.0"},
		"domain":               {ukCookieScope},
		"requested_token_type": {"auth_cookies"},
		"source_token_type":    {"refresh_token"},
		"source_token":         {refreshToken},
		"di.hw.version":        {"iPhone"},
		"di.sdk.version":       {"6.12.4"},
		"di.os.name":           {"iOS"},
		"di.os.version":        {"16.6"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ukCookieURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("x-amzn-identity-auth-domain", "api.amazon.co.uk")
	req.Header.Set("User-Agent", ukWebView)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("UK Alexa cookie exchange request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("UK Alexa cookie exchange: HTTP %d", resp.StatusCode)
	}
	var result struct {
		Response struct {
			Tokens struct {
				Cookies map[string][]struct{ Name, Value string } `json:"cookies"`
			} `json:"tokens"`
		} `json:"response"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("invalid UK Alexa cookie exchange response")
	}
	var cookies []*http.Cookie
	seen := make(map[string]string)
	for _, entry := range result.Response.Tokens.Cookies[ukCookieScope] {
		if entry.Name == "csrf" {
			continue // only accept the token from the command host itself
		}
		cookie := &http.Cookie{Name: entry.Name, Value: unwrapUKCookieValue(entry.Value)}
		// An exchange can include empty or otherwise unusable auxiliary
		// cookies. Don't forward them or lose the usable UK cookies.
		if cookie.Value == "" || cookie.Valid() != nil {
			continue
		}
		if prior, ok := seen[cookie.Name]; ok {
			if prior != cookie.Value {
				return nil, fmt.Errorf("UK Alexa cookie exchange returned conflicting cookies")
			}
			continue
		}
		seen[cookie.Name] = cookie.Value
		cookies = append(cookies, cookie)
	}
	if len(cookies) == 0 {
		return nil, fmt.Errorf("UK Alexa cookie exchange returned no UK cookies")
	}
	return cookies, nil
}

// The exchange encodes some cookie values with one pair of surrounding
// quotes, which can arrive as escaped quotes in the decoded JSON string.
func unwrapUKCookieValue(value string) string {
	for _, quote := range []string{"\\\"", "\""} {
		if len(value) >= 2*len(quote) && strings.HasPrefix(value, quote) && strings.HasSuffix(value, quote) {
			return value[len(quote) : len(value)-len(quote)]
		}
	}
	return value
}

func newUKCommandRequest(method, path string, body io.Reader, cookies []*http.Cookie) (*http.Request, error) {
	req, err := http.NewRequest(method, ukAlexaURL+path, body)
	if err != nil {
		return nil, err
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", ukWebView)
	req.Header.Set("DNT", "1")
	req.Header.Set("Origin", ukAlexaURL)
	req.Header.Set("Referer", ukAlexaURL+"/spa/index.html")
	return req, nil
}
