package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	defaultGitHubAPIBaseURL = "https://api.github.com"
	remoteYAMLEnvPrefix     = "READ_YAML_"
)

type remoteYAMLSource struct {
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
		location := strings.TrimSpace(values[name])
		if location == "" {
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
			Location: location,
			Filename: strings.TrimSpace(values[name+"_FILE"]),
		}
	}
	return sources, nil
}

func (dl *DataLoader) loadRemoteYAML(ctx context.Context, additionalData map[string]any) error {
	if dl.config.remoteYAMLErr != nil {
		return dl.config.remoteYAMLErr
	}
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
		source := dl.config.remoteYAML[name]
		gistID, isGist, err := parseGistLocation(source.Location)
		if err != nil {
			return err
		}

		var contents []byte
		if isGist {
			contents, err = dl.fetchGistYAML(ctx, name, gistID, source.Filename)
		} else {
			contents, err = dl.fetchRemoteYAML(ctx, source.Location)
		}
		if err != nil {
			return fmt.Errorf("failed to load remote YAML data %q: %w", name, err)
		}

		var document any
		if err := yaml.Unmarshal(contents, &document); err != nil {
			return fmt.Errorf("cannot decode yaml for remote data %q: %w", name, err)
		}
		additionalData[name] = document
	}
	return nil
}

func parseGistLocation(location string) (string, bool, error) {
	parsed, err := url.Parse(location)
	if err != nil {
		return "", false, fmt.Errorf("invalid remote YAML location %q: %w", location, err)
	}

	if parsed.Scheme == "" {
		if location == "" || strings.ContainsAny(location, "/\\?# \t\r\n") {
			return "", false, fmt.Errorf("remote YAML source %q must be an HTTP/HTTPS URL, Gist URL, or bare Gist ID", location)
		}
		return location, true, nil
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", false, fmt.Errorf("remote YAML URL %q must use HTTP or HTTPS", location)
	}
	if parsed.Host == "" {
		return "", false, fmt.Errorf("remote YAML URL %q has no host", location)
	}
	if !strings.EqualFold(parsed.Hostname(), "gist.github.com") {
		return "", false, nil
	}

	path := strings.Trim(parsed.Path, "/")
	parts := strings.Split(path, "/")
	if path == "" || len(parts) > 2 {
		return "", false, fmt.Errorf("invalid Gist URL %q", location)
	}
	return parts[len(parts)-1], true, nil
}

func (dl *DataLoader) fetchGistYAML(ctx context.Context, dataName, gistID, selectedFile string) ([]byte, error) {
	baseURL := dl.config.githubAPIBaseURL
	if baseURL == "" {
		baseURL = defaultGitHubAPIBaseURL
	}

	var gist gistResponse
	endpoint := strings.TrimRight(baseURL, "/") + "/gists/" + url.PathEscape(gistID)
	if err := dl.client.Get(ctx, &gist, endpoint); err != nil {
		return nil, fmt.Errorf("failed to fetch Gist %q: %w", gistID, err)
	}

	var (
		filename string
		file     gistFile
	)
	if selectedFile != "" {
		filename = selectedFile
		var exists bool
		file, exists = gist.Files[filename]
		if !exists {
			return nil, fmt.Errorf("Gist %q does not contain file %q", gistID, filename)
		}
	} else {
		switch len(gist.Files) {
		case 0:
			return nil, fmt.Errorf("Gist %q has no files", gistID)
		case 1:
			for filename, file = range gist.Files {
			}
		default:
			return nil, fmt.Errorf("Gist %q has multiple files; set READ_YAML_%s_FILE to select one", gistID, strings.ToUpper(dataName))
		}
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
		return nil, fmt.Errorf("failed to create YAML request for %q: %w", location, err)
	}

	resp, err := dl.client.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch YAML from %q: %w", location, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("failed to fetch YAML from %q: HTTP %s", location, resp.Status)
	}
	contents, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read YAML response from %q: %w", location, err)
	}
	return contents, nil
}
