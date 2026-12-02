package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"text/template"
	"time"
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
		handler     http.HandlerFunc
		source      func(serverURL string) remoteYAMLSource
		timeout     time.Duration
		wantErrText string
		wantErr     error
		wantAbsent  string
	}{
		{
			name: "malformed YAML",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("title: ["))
			},
			wantErrText: "cannot decode yaml",
			wantErr:     ErrDataFileInvalid,
		},
		{
			name: "non-success HTTP status",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("title: unavailable"))
			},
			wantErrText: "503",
		},
		{
			name:        "empty document",
			handler:     func(w http.ResponseWriter, r *http.Request) {},
			wantErrText: "empty",
		},
		{
			name: "document over the size limit",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("title: "))
				_, _ = w.Write([]byte(strings.Repeat("a", 10<<20)))
			},
			wantErrText: "exceeds",
		},
		{
			name: "server that never answers",
			handler: func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			},
			timeout: 50 * time.Millisecond,
			wantErr: context.DeadlineExceeded,
		},
		{
			name: "credentials in the URL stay out of the error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			source: func(serverURL string) remoteYAMLSource {
				return remoteYAMLSource{Location: strings.Replace(serverURL, "http://", "http://user:s3cr3t@", 1) + "/a.yaml?token=t0k3n"}
			},
			wantErrText: "503",
			wantAbsent:  "s3cr3t",
		},
		{
			name: "unparseable URL stays out of the error",
			source: func(string) remoteYAMLSource {
				return remoteYAMLSource{Location: "http://example.com:s3cr3t/a.yaml"}
			},
			wantErrText: "articles",
			wantAbsent:  "s3cr3t",
		},
		{
			name: "hostname without a scheme is not a Gist ID",
			source: func(string) remoteYAMLSource {
				return remoteYAMLSource{Location: "example.com"}
			},
			wantErrText: "bare Gist ID",
		},
		{
			name: "Gist URL without a Gist ID",
			source: func(string) remoteYAMLSource {
				return remoteYAMLSource{Location: "https://gist.github.com/octocat"}
			},
			wantErrText: "invalid Gist URL",
		},
		{
			name:    "Gist not found",
			handler: http.NotFound,
			source: func(string) remoteYAMLSource {
				return remoteYAMLSource{Location: "abc123"}
			},
			wantErr: ErrAPIRequest,
		},
		{
			name: "selected file missing from the Gist",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeGistResponse(t, w, map[string]any{
					"README.md": map[string]any{"content": "notes"},
				})
			},
			source: func(string) remoteYAMLSource {
				return remoteYAMLSource{Location: "abc123", Filename: "index.yaml"}
			},
			wantErrText: "does not contain file",
		},
		{
			name: "Gist without files",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeGistResponse(t, w, map[string]any{})
			},
			source: func(string) remoteYAMLSource {
				return remoteYAMLSource{Location: "abc123"}
			},
			wantErrText: "has no files",
		},
		{
			name: "truncated Gist file without a raw URL",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeGistResponse(t, w, map[string]any{
					"index.yaml": map[string]any{"content": "title: cut", "truncated": true},
				})
			},
			source: func(string) remoteYAMLSource {
				return remoteYAMLSource{Location: "abc123"}
			},
			wantErrText: "truncated",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := tc.handler
			if handler == nil {
				handler = func(w http.ResponseWriter, r *http.Request) {
					t.Errorf("unexpected request to %s", r.URL.Path)
				}
			}
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			source := remoteYAMLSource{Location: server.URL}
			if tc.source != nil {
				source = tc.source(server.URL)
			}
			loader := remoteYAMLTestLoader(server.URL, map[string]remoteYAMLSource{"articles": source})
			loader.config.yamlTimeout = tc.timeout
			data := make(map[string]any)

			err := loader.loadRemoteYAML(t.Context(), data)

			if err == nil {
				t.Fatal("loadRemoteYAML() returned nil error, want failure")
			}
			if !strings.Contains(err.Error(), tc.wantErrText) {
				t.Errorf("loadRemoteYAML() error = %q, want text %q", err, tc.wantErrText)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("loadRemoteYAML() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantAbsent != "" && strings.Contains(err.Error(), tc.wantAbsent) {
				t.Errorf("loadRemoteYAML() error = %q, want no %q", err, tc.wantAbsent)
			}
			if _, exists := data["articles"]; exists {
				t.Errorf("loadRemoteYAML() stored articles = %#v, want nothing stored", data["articles"])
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

			t.Setenv("DISABLE_DATA_FILES", "true")
			if _, err := LoadAndValidateConfig(); err != nil {
				t.Errorf("LoadAndValidateConfig() with data files disabled returned unexpected error: %v", err)
			}
		})
	}
}

func TestRemoteYAMLDisabledDataFiles(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
	}))
	t.Cleanup(server.Close)
	loader := remoteYAMLTestLoader("", map[string]remoteYAMLSource{
		"articles": {Location: server.URL},
	})
	loader.config.DisableDataFiles = true
	data := make(map[string]any)

	err := loader.loadRemoteYAML(t.Context(), data)

	if err != nil {
		t.Fatalf("loadRemoteYAML() returned unexpected error: %v", err)
	}
	if requests != 0 {
		t.Errorf("loadRemoteYAML() made %d requests with data files disabled, want 0", requests)
	}
	if len(data) != 0 {
		t.Errorf("loadRemoteYAML() data = %#v, want empty", data)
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
				if got, want := r.Header.Get("Authorization"), "Bearer test-token"; got != want {
					t.Errorf("Gist API Authorization header = %q, want %q", got, want)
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
			loader.client = NewGitHubAPIClient("test-token")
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
		envName     string
		dataName    string
		filename    string
		want        map[string]any
		wantErrText string
		wantSetting string
	}{
		{
			name:     "selected file",
			envName:  "READ_YAML_ARTICLES",
			dataName: "articles",
			filename: "second.yaml",
			want:     map[string]any{"selected": true},
		},
		{
			name:        "ambiguous files",
			envName:     "READ_YAML_ARTICLES",
			dataName:    "articles",
			wantErrText: "multiple files",
			wantSetting: "READ_YAML_ARTICLES_FILE",
		},
		{
			name:        "ambiguous files for a lowercase setting",
			envName:     "READ_YAML_my_links",
			dataName:    "my_links",
			wantErrText: "multiple files",
			wantSetting: "READ_YAML_my_links_FILE",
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
			t.Setenv(tc.envName, "abc123")
			t.Setenv(tc.envName+"_FILE", tc.filename)
			config := LoadConfig()
			config.githubAPIBaseURL = server.URL
			loader := NewDataLoader(config, NewGitHubAPIClient(""))
			data := make(map[string]any)

			err := loader.loadRemoteYAML(t.Context(), data)

			if tc.wantErrText != "" {
				if err == nil {
					t.Fatal("loadRemoteYAML() returned nil error, want multi-file ambiguity")
				}
				if !strings.Contains(err.Error(), tc.wantErrText) || !strings.Contains(err.Error(), tc.wantSetting) {
					t.Errorf("loadRemoteYAML() error = %q, want %q and setting %q", err, tc.wantErrText, tc.wantSetting)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadRemoteYAML() returned unexpected error: %v", err)
			}
			if got := data[tc.dataName]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("loadRemoteYAML() document = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestGistYAMLArticleIndexRendering(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeGistResponse(t, w, map[string]any{
			"README.md": map[string]any{"content": "notes"},
			"index.yaml": map[string]any{"content": `- title: Newest post
  url: https://www.patrickdap.com/post/newest/
  published_at: 2026-04-13T00:16:37.000Z
- title: Older post
  url: https://www.patrickdap.com/post/older/
  published_at: 2023-09-23T14:20:41.000Z
`},
		})
	}))
	t.Cleanup(server.Close)
	loader := remoteYAMLTestLoader(server.URL, map[string]remoteYAMLSource{
		"articles": {Location: "abc123", Filename: "index.yaml"},
	})
	data := make(map[string]any)
	tmpl := template.Must(template.New("articles").Funcs(TemplateFunctions()).Parse(
		`{{ range (take 1 .Data.articles) }}* [{{ .title }}]({{ .url }}?ref=github-profile) *(published on {{ .published_at | formatDate }})*{{ end }}`,
	))

	if err := loader.loadRemoteYAML(t.Context(), data); err != nil {
		t.Fatalf("loadRemoteYAML() returned unexpected error: %v", err)
	}
	output, err := executeTemplate(tmpl, &TemplateData{Data: data})

	if err != nil {
		t.Fatalf("executeTemplate() returned unexpected error: %v", err)
	}
	want := "* [Newest post](https://www.patrickdap.com/post/newest/?ref=github-profile) *(published on April 13, 2026)*\n"
	if got := string(output); got != want {
		t.Errorf("executeTemplate() = %q, want %q", got, want)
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

func TestPickGistFile(t *testing.T) {
	first := gistFile{Content: "first: true"}
	second := gistFile{Content: "second: true"}

	tests := []struct {
		name        string
		files       map[string]gistFile
		source      remoteYAMLSource
		wantName    string
		wantFile    gistFile
		wantErrText string
	}{
		{
			name:     "only file is used without a selector",
			files:    map[string]gistFile{"first.yaml": first},
			wantName: "first.yaml",
			wantFile: first,
		},
		{
			name:     "selector picks among several files",
			files:    map[string]gistFile{"first.yaml": first, "second.yaml": second},
			source:   remoteYAMLSource{Filename: "second.yaml"},
			wantName: "second.yaml",
			wantFile: second,
		},
		{
			name:        "selector names a missing file",
			files:       map[string]gistFile{"first.yaml": first},
			source:      remoteYAMLSource{Filename: "other.yaml"},
			wantErrText: `does not contain file "other.yaml"`,
		},
		{
			name:        "no files",
			files:       map[string]gistFile{},
			wantErrText: "has no files",
		},
		{
			name:        "several files without a selector",
			files:       map[string]gistFile{"first.yaml": first, "second.yaml": second},
			source:      remoteYAMLSource{EnvName: "READ_YAML_ARTICLES"},
			wantErrText: "set READ_YAML_ARTICLES_FILE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			name, file, err := pickGistFile("abc123", tc.files, tc.source)

			if tc.wantErrText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
					t.Errorf("pickGistFile() error = %v, want text %q", err, tc.wantErrText)
				}
				return
			}
			if err != nil {
				t.Fatalf("pickGistFile() returned unexpected error: %v", err)
			}
			if name != tc.wantName || file != tc.wantFile {
				t.Errorf("pickGistFile() = %q, %+v, want %q, %+v", name, file, tc.wantName, tc.wantFile)
			}
		})
	}
}
