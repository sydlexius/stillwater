package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sydlexius/stillwater/internal/library"
)

func TestApplyLibraryUpdate(t *testing.T) {
	ptr := func(v int) *int { return &v }
	yes := true
	// Every case starts from this library, so "unchanged" is checkable.
	// Path validation lives in handleUpdateLibrary, not here; see the
	// handler-level tests in handlers_library_test.go.
	start := library.Library{Name: "old", FSWatch: 1, FSPollInterval: 60}

	tests := []struct {
		name    string
		body    libraryUpdateBody
		wantErr bool
		want    library.Library
	}{
		{name: "empty body preserves all", want: start},
		{
			name: "all fields applied",
			body: libraryUpdateBody{Name: "new", Type: library.TypeRegular, FSWatch: ptr(3), FSPollInterval: ptr(300), NFOLockData: &yes},
			want: library.Library{Name: "new", Type: library.TypeRegular, FSWatch: 3, FSPollInterval: 300, NFOLockData: true},
		},
		{name: "explicit zero fs_watch", body: libraryUpdateBody{FSWatch: ptr(0)}, want: library.Library{Name: "old", FSPollInterval: 60}},
		{name: "bad type", body: libraryUpdateBody{Type: "classical"}, wantErr: true},
		{name: "fs_watch below range", body: libraryUpdateBody{FSWatch: ptr(-1)}, wantErr: true},
		{name: "fs_watch above range", body: libraryUpdateBody{FSWatch: ptr(4)}, wantErr: true},
		{name: "bad poll interval", body: libraryUpdateBody{FSPollInterval: ptr(61)}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := start
			msg := applyLibraryUpdate(&got, tc.body)
			if (msg != "") != tc.wantErr {
				t.Fatalf("message = %q, wantErr %v", msg, tc.wantErr)
			}
			// On error the caller discards the library, so only compare on success.
			if !tc.wantErr && got != tc.want {
				t.Errorf("library = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseSettingsImportRequest(t *testing.T) {
	// multipartReq builds an upload; an empty file string omits the file part.
	multipartReq := func(fallback, file string) *http.Request {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		t.Helper()
		if err := mw.WriteField("passphrase", "secret"); err != nil {
			t.Fatalf("WriteField passphrase: %v", err)
		}
		if err := mw.WriteField("admin_fallback_tokens", fallback); err != nil {
			t.Fatalf("WriteField admin_fallback_tokens: %v", err)
		}
		if file != "" {
			fw, err := mw.CreateFormFile("file", "backup.json")
			if err != nil {
				t.Fatalf("CreateFormFile: %v", err)
			}
			if _, err := fw.Write([]byte(file)); err != nil {
				t.Fatalf("write file part: %v", err)
			}
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("Close multipart writer: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return req
	}
	jsonReq := func(body string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		return req
	}
	brokenMultipart := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("junk"))
	brokenMultipart.Header.Set("Content-Type", "multipart/form-data")
	tooBig := strings.Repeat(" ", maxImportSize+1)

	tests := []struct {
		name         string
		req          *http.Request
		wantStatus   int
		wantMsg      string
		wantFallback bool
	}{
		{name: "json ok", req: jsonReq(`{"passphrase":"secret","envelope":{"version":"1.0"},"admin_fallback_tokens":true}`), wantFallback: true},
		{name: "json invalid", req: jsonReq("{"), wantStatus: http.StatusBadRequest, wantMsg: "invalid JSON"},
		{name: "json too large", req: jsonReq(tooBig), wantStatus: http.StatusRequestEntityTooLarge, wantMsg: "file exceeds 10MB limit"},
		{name: "fallback 1", req: multipartReq("1", `{"version":"1.0"}`), wantFallback: true},
		{name: "fallback true", req: multipartReq("true", `{"version":"1.0"}`), wantFallback: true},
		{name: "fallback on", req: multipartReq("on", `{"version":"1.0"}`), wantFallback: true},
		{name: "fallback off", req: multipartReq("no", `{"version":"1.0"}`)},
		{name: "broken multipart", req: brokenMultipart, wantStatus: http.StatusBadRequest, wantMsg: "request too large or invalid multipart form"},
		{name: "missing file", req: multipartReq("", ""), wantStatus: http.StatusBadRequest, wantMsg: "missing file field"},
		{name: "file invalid", req: multipartReq("", "{"), wantStatus: http.StatusBadRequest, wantMsg: "invalid JSON in uploaded file"},
		{name: "file too large", req: multipartReq("", tooBig), wantStatus: http.StatusRequestEntityTooLarge, wantMsg: "file exceeds 10MB limit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The HTTP server removes multipart temp files after a handler returns;
			// a direct call to the parser does not, so clean up here.
			t.Cleanup(func() {
				if tc.req.MultipartForm != nil {
					if err := tc.req.MultipartForm.RemoveAll(); err != nil {
						t.Errorf("remove multipart temp files: %v", err)
					}
				}
			})
			envelope, passphrase, fallback, status, msg := parseSettingsImportRequest(tc.req)
			if status != tc.wantStatus || msg != tc.wantMsg {
				t.Fatalf("got (%d, %q), want (%d, %q)", status, msg, tc.wantStatus, tc.wantMsg)
			}
			if fallback != tc.wantFallback {
				t.Errorf("fallback = %v, want %v", fallback, tc.wantFallback)
			}
			if tc.wantMsg == "" && (passphrase != "secret" || envelope.Version != "1.0") {
				t.Errorf("passphrase = %q, version = %q", passphrase, envelope.Version)
			}
		})
	}
}

func TestParseLibraryUpdateBody(t *testing.T) {
	jsonReq := func(body string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		return req
	}
	formReq := func(body string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req
	}

	tests := []struct {
		name    string
		req     *http.Request
		wantMsg string
		// check, when set, inspects the parsed body on success.
		check func(t *testing.T, body libraryUpdateBody)
	}{
		{name: "json invalid", req: jsonReq("{"), wantMsg: "invalid request body"},
		{
			name: "json explicit zero fs_watch is kept",
			req:  jsonReq(`{"fs_watch": 0}`),
			check: func(t *testing.T, body libraryUpdateBody) {
				if body.FSWatch == nil || *body.FSWatch != 0 {
					t.Errorf("FSWatch = %v, want a non-nil pointer to 0", body.FSWatch)
				}
			},
		},
		{
			name: "form without nfo_lock_data leaves it nil",
			req:  formReq("name=lib&path=/x"),
			check: func(t *testing.T, body libraryUpdateBody) {
				if body.NFOLockData != nil {
					t.Errorf("NFOLockData = %v, want nil (preserve existing)", *body.NFOLockData)
				}
			},
		},
		{name: "form empty nfo_lock_data rejected", req: formReq("nfo_lock_data="), wantMsg: "nfo_lock_data must be a boolean"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body, msg := parseLibraryUpdateBody(tc.req)
			if msg != tc.wantMsg {
				t.Fatalf("message = %q, want %q", msg, tc.wantMsg)
			}
			if tc.check != nil {
				tc.check(t, body)
			}
		})
	}
}
