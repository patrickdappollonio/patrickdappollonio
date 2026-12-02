package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultGitHubAPIBaseURL  = "https://api.github.com"
	remoteYAMLEnvPrefix      = "READ_YAML_"
	defaultRemoteYAMLTimeout = 30 * time.Second
	remoteYAMLMaxBytes       = 10 << 20
)

var gistIDPattern = regexp.MustCompile(`^[0-9a-fA-F]+$`)

// remoteYAMLSource is one READ_YAML_<NAME> setting. Its location can hold
// credentials and never appears in an error message.
type remoteYAMLSource struct {
	EnvName  string
	Location string
	Filename string
}

type gistResponse struct {
	Files map[string]gistFile `json:"files"`
}

type gistFile struct {
	Content   string `json:"content"`
	RawURL    string `json:"raw_url"`
	Truncated bool   `json:"truncated"`
}

func remoteYAMLSourcesFromEnv(environ []string) (map[string]remoteYAMLSource, error) {
	values := make(map[string]string)
	for _, variable := range environ {
		name, value, ok := strings.Cut(variable, "=")
		if ok && strings.HasPrefix(name, remoteYAMLEnvPrefix) && len(name) > len(remoteYAMLEnvPrefix) {
			values[name] = value
		}
	}

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)

	sources := make(map[string]remoteYAMLSource)
	sourceNames := make(map[string]string)
	for _, name := range names {
		value := strings.TrimSpace(values[name])
		if value == "" {
			continue
		}
		if strings.HasSuffix(name, "_FILE") {
			sourceName := strings.TrimSuffix(name, "_FILE")
			if strings.TrimSpace(values[sourceName]) == "" {
				return nil, fmt.Errorf("remote YAML file selector %q requires a non-empty %q setting; the _FILE suffix is reserved for Gist file selection", name, sourceName)
			}
			continue
		}

		dataName := strings.ToLower(strings.TrimPrefix(name, remoteYAMLEnvPrefix))
		if previousName, exists := sourceNames[dataName]; exists {
			return nil, fmt.Errorf("remote YAML environment variables %q and %q normalize to the same data name %q; rename one setting", previousName, name, dataName)
		}
		sourceNames[dataName] = name
		sources[dataName] = remoteYAMLSource{
			EnvName:  name,
			Location: value,
			Filename: strings.TrimSpace(values[name+"_FILE"]),
		}
	}
	return sources, nil
}

func (dl *DataLoader) loadRemoteYAML(ctx context.Context, additionalData map[string]any) error {
	if dl.config.DisableDataFiles {
		return nil
	}

	names := make([]string, 0, len(dl.config.remoteYAML))
	for name := range dl.config.remoteYAML {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if _, exists := additionalData[name]; exists {
			return fmt.Errorf("remote YAML data name %q conflicts with local data", name)
		}
	}

	for _, name := range names {
		document, err := dl.loadRemoteYAMLSource(ctx, dl.config.remoteYAML[name])
		if err != nil {
			return fmt.Errorf("failed to load remote YAML data %q: %w", name, err)
		}
		additionalData[name] = document
	}
	return nil
}

func (dl *DataLoader) loadRemoteYAMLSource(ctx context.Context, source remoteYAMLSource) (any, error) {
	timeout := dl.config.yamlTimeout
	if timeout <= 0 {
		timeout = defaultRemoteYAMLTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	gistID, isGist, err := parseGistLocation(source.Location)
	if err != nil {
		return nil, err
	}

	var contents []byte
	if isGist {
		contents, err = dl.fetchGistYAML(ctx, source, gistID)
	} else {
		contents, err = dl.fetchRemoteYAML(ctx, source.Location)
	}
	if err != nil {
		return nil, err
	}

	var document any
	if err := yaml.Unmarshal(contents, &document); err != nil {
		return nil, fmt.Errorf("cannot decode yaml: %w: %w", ErrDataFileInvalid, err)
	}
	if document == nil {
		return nil, errors.New("remote YAML document is empty")
	}
	return document, nil
}

func parseGistLocation(location string) (string, bool, error) {
	parsed, err := url.Parse(location)
	if err != nil {
		return "", false, errors.New("remote YAML location is not a valid URL")
	}

	if parsed.Scheme == "" {
		if !gistIDPattern.MatchString(location) {
			return "", false, errors.New("remote YAML source must be an HTTP/HTTPS URL, Gist URL, or bare Gist ID")
		}
		return location, true, nil
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", false, errors.New("remote YAML URL must use HTTP or HTTPS")
	}
	if parsed.Host == "" {
		return "", false, errors.New("remote YAML URL has no host")
	}
	if !strings.EqualFold(parsed.Hostname(), "gist.github.com") {
		return "", false, nil
	}

	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	gistID := parts[len(parts)-1]
	if len(parts) > 2 || !gistIDPattern.MatchString(gistID) {
		return "", false, errors.New("invalid Gist URL: it must end in a Gist ID")
	}
	return gistID, true, nil
}

func (dl *DataLoader) fetchGistYAML(ctx context.Context, source remoteYAMLSource, gistID string) ([]byte, error) {
	baseURL := dl.config.githubAPIBaseURL
	if baseURL == "" {
		baseURL = defaultGitHubAPIBaseURL
	}

	var gist gistResponse
	endpoint := strings.TrimRight(baseURL, "/") + "/gists/" + url.PathEscape(gistID)
	if err := dl.client.Get(ctx, &gist, endpoint); err != nil {
		return nil, fmt.Errorf("failed to fetch Gist %q: %w", gistID, err)
	}

	filename, file, err := pickGistFile(gistID, gist.Files, source)
	if err != nil {
		return nil, err
	}

	if !file.Truncated {
		return []byte(file.Content), nil
	}
	if file.RawURL == "" {
		return nil, fmt.Errorf("Gist %q file %q is truncated and has no raw URL", gistID, filename)
	}
	contents, err := dl.fetchRemoteYAML(ctx, file.RawURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch full content for Gist file %q: %w", filename, err)
	}
	return contents, nil
}

func (dl *DataLoader) fetchRemoteYAML(ctx context.Context, location string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, errors.New("remote YAML location is not a valid URL")
	}

	resp, err := dl.client.httpClient.Do(req)
	if err != nil {
		// A *url.Error prints the request URL; its cause does not.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("failed to fetch YAML: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("failed to fetch YAML: HTTP %s", resp.Status)
	}
	contents, err := io.ReadAll(io.LimitReader(resp.Body, remoteYAMLMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read YAML response: %w", err)
	}
	if len(contents) > remoteYAMLMaxBytes {
		return nil, fmt.Errorf("remote YAML response exceeds the limit of %d bytes", remoteYAMLMaxBytes)
	}
	return contents, nil
}

func pickGistFile(gistID string, files map[string]gistFile, source remoteYAMLSource) (string, gistFile, error) {
	if source.Filename != "" {
		file, exists := files[source.Filename]
		if !exists {
			return "", gistFile{}, fmt.Errorf("Gist %q does not contain file %q", gistID, source.Filename)
		}
		return source.Filename, file, nil
	}

	switch len(files) {
	case 0:
		return "", gistFile{}, fmt.Errorf("Gist %q has no files", gistID)
	case 1:
		for filename, file := range files {
			return filename, file, nil
		}
	}
	return "", gistFile{}, fmt.Errorf("Gist %q has multiple files; set %s_FILE to select one", gistID, source.EnvName)
}
