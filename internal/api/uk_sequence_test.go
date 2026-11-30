package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type sequenceTransport func(*http.Request) (*http.Response, error)

func (f sequenceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func sequenceResponse(status int, body string, headers http.Header) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: headers}
}

func checkSequenceTarget(t *testing.T, req *http.Request, commandType, customerID, locale string) {
	t.Helper()
	var payload struct {
		SequenceJSON string `json:"sequenceJson"`
	}
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	var sequence struct {
		StartNode struct {
			Type             string
			OperationPayload map[string]string
		}
	}
	if err := json.Unmarshal([]byte(payload.SequenceJSON), &sequence); err != nil {
		t.Fatal(err)
	}
	p := sequence.StartNode.OperationPayload
	if sequence.StartNode.Type != commandType || p["customerId"] != customerID ||
		p["deviceSerialNumber"] != "fixture-device" || p["locale"] != locale {
		t.Fatalf("unexpected target payload: %+v", sequence)
	}
	textField := "text"
	if commandType == "Alexa.Speak" {
		textField = "textToSpeak"
	}
	if p[textField] != "fixture message" {
		t.Errorf("unexpected message: %q", p[textField])
	}
}

func TestUKTargetedSequence(t *testing.T) {
	for _, tc := range []struct {
		name, command, wantType, wantError string
		csrf                               bool
		status, wantRequests               int
	}{
		{"text", "textcommand:fixture message", "Alexa.TextCommand", "", true, 200, 3},
		{"speak", "speak:fixture message", "Alexa.Speak", "", true, 200, 3},
		{"no replay after rejection", "textcommand:fixture message", "Alexa.TextCommand", "HTTP 400", true, 400, 3},
		{"no stale CSRF fallback", "textcommand:fixture message", "Alexa.TextCommand", "did not return a CSRF cookie", false, 200, 2},
		{"do not follow command redirect", "speak:fixture message", "Alexa.Speak", "HTTP 307", true, 307, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			c := &Client{amazonDomain: "amazon.com", amazonLocal: "amazon.co.uk",
				refreshToken: "fixture-refresh", customerID: "fixture-first-device-owner"}
			c.httpClient = &http.Client{Transport: sequenceTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				switch requests {
				case 1:
					if req.Method != http.MethodPost || req.URL.String() != ukCookieURL {
						t.Fatalf("unexpected exchange request: %s %s", req.Method, req.URL)
					}
					if err := req.ParseForm(); err != nil {
						t.Fatal(err)
					}
					if req.PostForm.Get("domain") != ukCookieScope || req.PostForm.Get("source_token") != "fixture-refresh" {
						t.Fatal("wrong cookie scope or fixture token")
					}
					return sequenceResponse(200, `{"response":{"tokens":{"cookies":{
						".amazon.co.uk":[
							{"Name":"session-id","Value":"\\\"fixture-uk\\\""},
							{"Name":"session-id","Value":"fixture-uk"},
							{"Name":"optional","Value":""},
							{"Name":"invalid","Value":"fixture;invalid"},
							{"Name":"csrf","Value":"fixture-stale"}
						],
						".amazon.com":[{"Name":"session-id","Value":"fixture-us"}]
					}}}}`, nil), nil
				case 2:
					if req.Method != http.MethodGet || req.URL.String() != ukAlexaURL+"/api/language" ||
						req.Header.Get("Cookie") != "session-id=fixture-uk" || req.Header.Get("csrf") != "" {
						t.Fatalf("unexpected CSRF request: %s %s %v", req.Method, req.URL, req.Header)
					}
					headers := http.Header{}
					if tc.csrf {
						headers.Add("Set-Cookie", "csrf=fixture-command; Path=/; Secure")
					}
					return sequenceResponse(200, "{}", headers), nil
				case 3:
					if req.Method != http.MethodPost || req.URL.String() != ukAlexaURL+"/api/behaviors/preview" ||
						req.Header.Get("Cookie") != "session-id=fixture-uk; csrf=fixture-command" ||
						req.Header.Get("csrf") != "fixture-command" || req.Header.Get("Origin") != ukAlexaURL {
						t.Fatalf("unexpected preview request: %s %s %v", req.Method, req.URL, req.Header)
					}
					checkSequenceTarget(t, req, tc.wantType, "fixture-selected-owner", "en-GB")
					return sequenceResponse(tc.status, "fixture-response-body", http.Header{
						"Location": {"https://example.invalid/redirect"},
					}), nil
				default:
					t.Fatal("unexpected request or replay")
					return nil, nil
				}
			})}
			err := c.SequenceCommand(&Device{DeviceType: "fixture-model", SerialNumber: "fixture-device",
				DeviceOwnerCustomerID: "fixture-selected-owner"}, tc.command)
			if tc.wantError == "" && err != nil ||
				tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("SequenceCommand error = %v, want %q", err, tc.wantError)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-response-body") {
				t.Fatal("response body was exposed")
			}
			if requests != tc.wantRequests {
				t.Fatalf("got %d requests, want %d", requests, tc.wantRequests)
			}
		})
	}
}

func TestUKCookieExchangeRejectsUnusableOrConflictingCookies(t *testing.T) {
	for _, tc := range []struct {
		name, cookieJSON, wantError string
	}{
		{"no usable UK cookies", "[{\"Name\":\"ignored\",\"Value\":\"\"},{\"Name\":\"bad\",\"Value\":\"bad;value\"}]", "returned no UK cookies"},
		{"conflicting values", "[{\"Name\":\"session-id\",\"Value\":\"fixture-one\"},{\"Name\":\"session-id\",\"Value\":\"fixture-two\"}]", "returned conflicting cookies"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: sequenceTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != ukCookieURL {
					t.Fatalf("unexpected request: %s", req.URL)
				}
				body := "{\"response\":{\"tokens\":{\"cookies\":{\".amazon.co.uk\":" + tc.cookieJSON + ",\".amazon.com\":[{\"Name\":\"session-id\",\"Value\":\"fixture-us\"}]}}}}"
				return sequenceResponse(http.StatusOK, body, nil), nil
			})}
			if _, err := fetchUKCommandCookies(client, "fixture-refresh"); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("cookie exchange error = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestNonUKTargetedSequenceUsesSelectedOwner(t *testing.T) {
	requests := 0
	c := &Client{amazonDomain: "amazon.com", customerID: "fixture-first-device-owner",
		csrf: "fixture-us", httpClient: &http.Client{Transport: sequenceTransport(func(req *http.Request) (*http.Response, error) {
			requests++
			if req.Method != http.MethodPost || req.URL.String() != "https://pitangui.amazon.com/api/behaviors/preview" ||
				req.Header.Get("csrf") != "fixture-us" {
				t.Fatalf("non-UK transport changed: %s %s %v", req.Method, req.URL, req.Header)
			}
			checkSequenceTarget(t, req, "Alexa.TextCommand", "fixture-selected-owner", "en-US")
			return sequenceResponse(200, "{}", nil), nil
		})}}
	if err := c.SequenceCommand(&Device{DeviceType: "fixture-model", SerialNumber: "fixture-device",
		DeviceOwnerCustomerID: "fixture-selected-owner"}, "textcommand:fixture message"); err != nil {
		t.Fatal(err)
	}
	if err := c.SequenceCommand(&Device{SerialNumber: "fixture-device"}, "speak:fixture message"); err == nil {
		t.Fatal("expected missing owner to prevent dispatch")
	}
	if requests != 1 {
		t.Fatalf("got %d requests, want 1", requests)
	}
}
