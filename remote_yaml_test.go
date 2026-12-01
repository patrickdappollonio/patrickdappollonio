package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"text/template"
)

func TestRemoteYAMLNamedDataExposure(t *testing.T) {
	clearRemoteYAMLEnvironment(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("title: Remote articles\nentries:\n  - name: First\n    draft: false\n  - name: Second\n    draft: true\nsettings:\n  per_page: 2\n"))
	}))
	t.Cleanup(server.Close)

	t.Setenv("READ_YAML_ARTICLES", server.URL)
	t.Setenv("DISABLE_RSS", "true")
	t.Setenv("DISABLE_PULL_REQUESTS", "true")
	t.Setenv("DISABLE_STARRED_REPOS", "true")
	t.Setenv("DISABLE_DATA_FILES", "false")
	config := LoadConfig()

	data, err := NewDataLoader(config, NewGitHubAPIClient("")).LoadAllData(t.Context())

	if err != nil {
		t.Fatalf("LoadAllData() returned unexpected error: %v", err)
	}
	wantArticles := map[string]any{
		"title": "Remote articles",
		"entries": []any{
			map[string]any{"name": "First", "draft": false},
			map[string]any{"name": "Second", "draft": true},
		},
		"settings": map[string]any{"per_page": 2},
	}
	if got := data.Data["articles"]; !reflect.DeepEqual(got, wantArticles) {
		t.Errorf("LoadAllData() articles = %#v, want %#v", got, wantArticles)
	}
	if _, exists := data.Data["ARTICLES"]; exists {
		t.Error("LoadAllData() exposed uppercase ARTICLES, want lowercase articles")
	}

	tmpl := template.Must(template.New("remote").Parse(`{{ index .Data.articles "title" }}:{{ index (index .Data.articles "settings") "per_page" }}:{{ (index .Data.repos 0).name }}`))
	output, err := executeTemplate(tmpl, data)
	if err != nil {
		t.Fatalf("executeTemplate() returned unexpected error: %v", err)
	}
	if got, want := string(output), "Remote articles:2:http-server\n"; got != want {
		t.Errorf("executeTemplate() = %q, want %q", got, want)
	}
}

func TestRemoteYAMLErrors(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantErrText string
	}{
		{
			name:        "malformed YAML",
			status:      http.StatusOK,
			body:        "title: [",
			wantErrText: "cannot decode yaml",
		},
		{
			name:        "non-success HTTP status",
			status:      http.StatusServiceUnavailable,
			body:        "title: unavailable",
			wantErrText: "503",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			loader := remoteYAMLTestLoader("", map[string]remoteYAMLSource{
				"articles": {Location: server.URL},
			})
			data := make(map[string]any)

			err := loader.loadRemoteYAML(t.Context(), data)

			if err == nil {
				t.Fatal("loadRemoteYAML() returned nil error, want failure")
			}
			if !strings.Contains(err.Error(), tc.wantErrText) {
				t.Errorf("loadRemoteYAML() error = %q, want text %q", err, tc.wantErrText)
			}
		})
	}
}

func TestRemoteYAMLLocalNameCollision(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("title: remote"))
	}))
	t.Cleanup(server.Close)
	loader := remoteYAMLTestLoader("", map[string]remoteYAMLSource{
		"articles": {Location: server.URL},
	})
	data := map[string]any{"articles": "local"}

	err := loader.loadRemoteYAML(t.Context(), data)

	if err == nil {
		t.Fatal("loadRemoteYAML() returned nil error, want local-name collision")
	}
	if !strings.Contains(err.Error(), "local data") || !strings.Contains(err.Error(), "articles") {
		t.Errorf("loadRemoteYAML() error = %q, want local data name %q", err, "articles")
	}
	if got, want := data["articles"], "local"; got != want {
		t.Errorf("loadRemoteYAML() local data = %v, want %v", got, want)
	}
}

func TestRemoteYAMLEnvironmentErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("title: remote"))
	}))
	t.Cleanup(server.Close)

	tests := []struct {
		name         string
		settings     map[string]string
		wantErrTexts []string
	}{
		{
			name: "duplicate normalized names",
			settings: map[string]string{
				"READ_YAML_ARTICLES": server.URL + "/uppercase.yaml",
				"READ_YAML_articles": server.URL + "/lowercase.yaml",
			},
			wantErrTexts: []string{"READ_YAML_ARTICLES", "READ_YAML_articles", "articles"},
		},
		{
			name: "orphan file selector",
			settings: map[string]string{
				"READ_YAML_ARTICLES_FILE": "articles.yaml",
			},
			wantErrTexts: []string{"READ_YAML_ARTICLES_FILE", "requires", "READ_YAML_ARTICLES"},
		},
		{
			name: "reserved source suffix",
			settings: map[string]string{
				"READ_YAML_CONFIG_FILE": server.URL + "/config.yaml",
			},
			wantErrTexts: []string{"READ_YAML_CONFIG_FILE", "_FILE", "reserved"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearRemoteYAMLEnvironment(t)
			for name, value := range tc.settings {
				t.Setenv(name, value)
			}

			_, err := LoadAndValidateConfig()
			if err == nil {
				t.Fatal("LoadAndValidateConfig() returned nil error, want invalid remote YAML environment")
			}
			for _, want := range tc.wantErrTexts {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("LoadAndValidateConfig() error = %q, want text %q", err, want)
				}
			}

			loader := NewDataLoader(LoadConfig(), NewGitHubAPIClient(""))
			err = loader.loadRemoteYAML(t.Context(), make(map[string]any))
			if err == nil {
				t.Fatal("loadRemoteYAML() returned nil error, want stored configuration error")
			}
			for _, want := range tc.wantErrTexts {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("loadRemoteYAML() error = %q, want text %q", err, want)
				}
			}
		})
	}
}

func TestGistYAMLSourceSelection(t *testing.T) {
	tests := []struct {
		name     string
		location string
	}{
		{name: "bare Gist ID", location: "abc123"},
		{name: "Gist URL", location: "https://gist.github.com/octocat/abc123"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/gists/abc123" {
					t.Errorf("Gist API path = %q, want %q", r.URL.Path, "/gists/abc123")
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				writeGistResponse(t, w, map[string]any{
					"articles.yaml": map[string]any{"content": "title: from Gist"},
				})
			}))
			t.Cleanup(server.Close)
			loader := remoteYAMLTestLoader(server.URL, map[string]remoteYAMLSource{
				"articles": {Location: tc.location},
			})
			data := make(map[string]any)

			err := loader.loadRemoteYAML(t.Context(), data)

			if err != nil {
				t.Fatalf("loadRemoteYAML() returned unexpected error: %v", err)
			}
			want := map[string]any{"title": "from Gist"}
			if got := data["articles"]; !reflect.DeepEqual(got, want) {
				t.Errorf("loadRemoteYAML() document = %#v, want %#v", got, want)
			}
		})
	}
}

func TestGistYAMLFileSelection(t *testing.T) {
	tests := []struct {
		name        string
		filename    string
		want        map[string]any
		wantErrText string
	}{
		{
			name:     "selected file",
			filename: "second.yaml",
			want:     map[string]any{"selected": true},
		},
		{
			name:        "ambiguous files",
			wantErrText: "multiple files",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeGistResponse(t, w, map[string]any{
					"first.yaml":  map[string]any{"content": "selected: false"},
					"second.yaml": map[string]any{"content": "selected: true"},
				})
			}))
			t.Cleanup(server.Close)
			clearRemoteYAMLEnvironment(t)
			t.Setenv("READ_YAML_ARTICLES", "abc123")
			t.Setenv("READ_YAML_ARTICLES_FILE", tc.filename)
			config := LoadConfig()
			config.githubAPIBaseURL = server.URL
			loader := NewDataLoader(config, NewGitHubAPIClient(""))
			data := make(map[string]any)

			err := loader.loadRemoteYAML(t.Context(), data)

			if tc.wantErrText != "" {
				if err == nil {
					t.Fatal("loadRemoteYAML() returned nil error, want multi-file ambiguity")
				}
				if !strings.Contains(err.Error(), tc.wantErrText) || !strings.Contains(err.Error(), "READ_YAML_ARTICLES_FILE") {
					t.Errorf("loadRemoteYAML() error = %q, want %q and file-setting guidance", err, tc.wantErrText)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadRemoteYAML() returned unexpected error: %v", err)
			}
			if got := data["articles"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("loadRemoteYAML() document = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestGistYAMLTruncatedFile(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gists/abc123":
			w.Header().Set("Content-Type", "application/json")
			writeGistResponse(t, w, map[string]any{
				"articles.yaml": map[string]any{
					"content":   "title: incomplete",
					"raw_url":   server.URL + "/raw/articles.yaml",
					"truncated": true,
				},
			})
		case "/raw/articles.yaml":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("title: complete\nitems:\n  - one\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	loader := remoteYAMLTestLoader(server.URL, map[string]remoteYAMLSource{
		"articles": {Location: "abc123"},
	})
	data := make(map[string]any)

	err := loader.loadRemoteYAML(t.Context(), data)

	if err != nil {
		t.Fatalf("loadRemoteYAML() returned unexpected error: %v", err)
	}
	want := map[string]any{"title": "complete", "items": []any{"one"}}
	if got := data["articles"]; !reflect.DeepEqual(got, want) {
		t.Errorf("loadRemoteYAML() document = %#v, want %#v", got, want)
	}
}

func remoteYAMLTestLoader(apiBaseURL string, sources map[string]remoteYAMLSource) *DataLoader {
	config := Config{
		Username:         "octocat",
		DisableRSS:       true,
		DisablePRs:       true,
		DisableStars:     true,
		githubAPIBaseURL: apiBaseURL,
		remoteYAML:       sources,
	}
	return NewDataLoader(config, NewGitHubAPIClient(""))
}

func clearRemoteYAMLEnvironment(t *testing.T) {
	t.Helper()
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		if strings.HasPrefix(name, "READ_YAML_") {
			t.Setenv(name, "")
		}
	}
}

func writeGistResponse(t *testing.T, w http.ResponseWriter, files map[string]any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(map[string]any{"files": files}); err != nil {
		t.Errorf("failed to encode Gist response: %v", err)
	}
}
