package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUKVoiceHistory(t *testing.T) {
	requests := []string{}
	client := &Client{amazonDomain: "amazon.com", amazonLocal: "amazon.co.uk", refreshToken: "fixture-refresh"}
	client.httpClient = &http.Client{Transport: sequenceTransport(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.Method+" "+req.URL.Path)
		if response := historySessionFixture(t, req); response != nil {
			return response, nil
		}
		start, end := checkHistoryRequest(t, req)
		if start != 100 || end != 200 {
			t.Fatalf("wrong requested window: %d to %d", start, end)
		}
		return sequenceResponse(200, `{"alexaHistoryRecords":[
			{"timestamp":110,"title":"Fixture earlier","deviceInfo":{"deviceSerialNumber":"fixture-device"}},
			{"timestamp":"119","title":"Fixture later","subTitle":"Fixture response","deviceInfo":[{"deviceSerialNumber":"fixture-device"}]},
			{"timestamp":90,"title":"Outside window","deviceInfo":{"deviceSerialNumber":"fixture-device"}},
			{"timestamp":120,"title":"Unattributed"},
			{"timestamp":121,"title":"Wake word only","utteranceType":"WAKE_WORD_ONLY","deviceInfo":{"deviceSerialNumber":"fixture-device"}}
		]}`, nil), nil
	})}
	records, err := client.GetVoiceHistory(100, 200)
	if err != nil || len(records) != 2 || records[0].CustomerUtterance != "Fixture later" ||
		records[0].AlexaResponse != "Fixture response" || records[1].CustomerUtterance != "Fixture earlier" {
		t.Fatalf("unexpected fixture results: %v err %v", records, err)
	}
	if len(requests) != 4 || requests[0] != "POST /ap/exchangetoken/cookies" ||
		requests[1] != "GET /alexa-privacy/apd/rvh" || requests[2] != "POST /auth/token" {
		t.Fatalf("unexpected route order: %v", requests)
	}
}

func TestUKAskSendsOnceAndMatchesExactDeviceAndQuestion(t *testing.T) {
	client := &Client{amazonDomain: "amazon.com", amazonLocal: "amazon.co.uk", refreshToken: "fixture-refresh"}
	sends := 0
	polls := 0
	client.httpClient = &http.Client{Transport: sequenceTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case ukAlexaURL + "/api/language":
			return sequenceResponse(200, "{}", http.Header{"Set-Cookie": {"csrf=fixture-command; Path=/; Secure"}}), nil
		case ukAlexaURL + "/api/behaviors/preview":
			sends++
			if req.Header.Get("csrf") != "fixture-command" {
				t.Fatal("command must not use the activity CSRF")
			}
			return sequenceResponse(200, "{}", nil), nil
		}
		if response := historySessionFixture(t, req); response != nil {
			return response, nil
		}
		start, end := checkHistoryRequest(t, req)
		if end < start || end-start > 5000 || sends != 1 {
			t.Fatalf("unexpected attempt or query window: sends=%d, window=%dms", sends, end-start)
		}
		polls++
		if polls == 1 {
			return sequenceResponse(200, `{"alexaHistoryRecords":[]}`, nil), nil
		}
		answer := func(serial, prompt, response string) map[string]any {
			return map[string]any{"timestamp": start + 1, "title": prompt, "subTitle": response,
				"deviceInfo": map[string]string{"deviceSerialNumber": serial}}
		}
		body, err := json.Marshal(map[string]any{"alexaHistoryRecords": []any{
			answer("fixture-device-other", "Fixture question?", "Wrong device reply"),
			answer("fixture-device", "Fixture question plus suffix", "Wrong question reply"),
			answer("fixture-device", "Fixture question!", "Matching reply"),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return sequenceResponse(200, string(body), nil), nil
	})}
	device := &Device{SerialNumber: "fixture-device", DeviceType: "fixture-model", DeviceOwnerCustomerID: "fixture-owner"}
	reply, err := client.Ask(device, "FIXTURE question?", 5*time.Second)
	if err != nil || reply != "Matching reply" || sends != 1 || polls != 2 {
		t.Fatalf("reply=%q error=%v sends=%d polls=%d", reply, err, sends, polls)
	}
}

func TestUKAskDoesNotSendWhenHistoryPreflightFails(t *testing.T) {
	client := &Client{amazonLocal: "amazon.co.uk", refreshToken: "fixture-refresh"}
	requests := 0
	client.httpClient = &http.Client{Transport: sequenceTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() == ukPrivacyURL {
			// The response body might contain session details; do not log it.
			return sequenceResponse(503, "fixture-sensitive-body", nil), nil
		}
		if req.URL.String() != ukCookieURL {
			t.Fatal("unexpected call after preflight failed")
		}
		return historySessionFixture(t, req), nil
	})}
	_, err := client.Ask(&Device{SerialNumber: "fixture-device"}, "Fixture question?", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "no command sent") ||
		!strings.Contains(err.Error(), "HTTP 503") || strings.Contains(err.Error(), "fixture-sensitive-body") || requests != 2 {
		t.Fatalf("unexpected preflight result: %v, requests=%d", err, requests)
	}
}

func TestUKHistoryRejectsMissingRecordListAndAmbiguousActivityToken(t *testing.T) {
	if _, err := parseUKHistory([]byte(`{"unexpected":[]}`), 100, 200); err == nil {
		t.Fatal("unexpected schema was treated as an empty history")
	}
	if token := pageActivityToken(`<meta name="csrf-token" content="first"><meta name="csrf-token" content="second">`); token != "" {
		t.Fatal("ambiguous activity token was accepted")
	}
	if token := pageActivityToken(`<meta name="csrf-token" content="one&#10;two">`); token != "" {
		t.Fatal("activity token with newline was accepted")
	}
}

func historySessionFixture(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	switch req.URL.String() {
	case ukCookieURL:
		return sequenceResponse(200, `{"response":{"tokens":{"cookies":{".amazon.co.uk":[{"Name":"session-id","Value":"fixture-uk"}]}}}}`, nil)
	case ukPrivacyURL:
		if req.Method != http.MethodGet || req.Header.Get("Cookie") != "session-id=fixture-uk" ||
			req.Header.Get("Authorization") != "" || req.Header.Get("csrf") != "" {
			t.Fatalf("unexpected privacy request: %s %v", req.Method, req.Header)
		}
		return sequenceResponse(200, `<meta CONTENT='fixture-activity' name="csrf-token">`, nil)
	case alexaAccessTokenURL:
		if req.Method != http.MethodPost || req.Header.Get("Cookie") != "" {
			t.Fatalf("unexpected access token request: %s %v", req.Method, req.Header)
		}
		if err := req.ParseForm(); err != nil || req.PostForm.Get("source_token") != "fixture-refresh" {
			t.Fatal("wrong fixture access token form")
		}
		return sequenceResponse(200, `{"access_token":"fixture-access"}`, nil)
	default:
		return nil
	}
}

func checkHistoryRequest(t *testing.T, req *http.Request) (int64, int64) {
	t.Helper()
	if req.URL.Scheme+"://"+req.URL.Host+req.URL.Path != ukHistoryURL ||
		req.Method != http.MethodPost || req.Header.Get("csrf") != "" ||
		req.Header.Get("Authorization") != "Bearer fixture-access" ||
		req.Header.Get("anti-csrftoken-a2z") != "fixture-activity" ||
		req.Header.Get("Cookie") != "session-id=fixture-uk" {
		t.Fatalf("unexpected history request: %s %s %v", req.Method, req.URL, req.Header)
	}
	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body) != 1 {
		t.Fatalf("unexpected history body: %v", err)
	}
	if value, ok := body["previousRequestToken"]; !ok || value != nil {
		t.Fatal("history must not paginate")
	}
	start, e1 := strconv.ParseInt(req.URL.Query().Get("startTime"), 10, 64)
	end, e2 := strconv.ParseInt(req.URL.Query().Get("endTime"), 10, 64)
	if e1 != nil || e2 != nil {
		t.Fatal("history must use an exact time window")
	}
	return start, end
}
