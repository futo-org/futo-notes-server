package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

type runner struct {
	name      string
	opts      options
	env       *environment
	ref       *target
	goTarget  *target
	result    runResult
	startedAt time.Time
}

type target struct {
	name       string
	baseURL    string
	client     *http.Client
	identities map[string]string
	reverse    map[string]string
}

type requestSpec struct {
	Method      string
	Path        string
	Body        []byte
	ContentType string
	Headers     map[string]string
	Auth        string
	Cookie      string
	WantStatus  int
	Binds       []binding
	Frames      bool
	CheckJSON   func(any) []string
}

type binding struct {
	Path        string
	Placeholder string
}

type wireResponse struct {
	Status int
	Header http.Header
	Body   []byte
	JSON   any
}

type responsePair struct {
	Ref wireResponse
	Go  wireResponse
	OK  bool
}

func newRunner(name string, opts options, env *environment) *runner {
	return &runner{
		name: name, opts: opts, env: env, startedAt: time.Now(),
		ref:      &target{name: "postgres", baseURL: fmt.Sprintf("http://127.0.0.1:%d", opts.refPort), client: &http.Client{Timeout: 3 * time.Minute}, identities: map[string]string{}, reverse: map[string]string{}},
		goTarget: &target{name: "sqlite", baseURL: fmt.Sprintf("http://127.0.0.1:%d", opts.goPort), client: &http.Client{Timeout: 3 * time.Minute}, identities: map[string]string{}, reverse: map[string]string{}},
	}
}

func (r *runner) enabled(name string) bool {
	return len(r.opts.scenarios) == 0 || r.opts.scenarios[name]
}

func (r *runner) step(ctx context.Context, scenario, name string, spec requestSpec) responsePair {
	label := r.name + "/" + scenario + "/" + name
	r.result.Steps++
	return r.stepNamed(ctx, label, spec)
}

func (r *runner) stepNamed(ctx context.Context, label string, spec requestSpec) responsePair {
	type namedOutcome struct {
		target   *target
		response wireResponse
		err      error
	}
	results := make(chan namedOutcome, 2)
	for _, tgt := range []*target{r.ref, r.goTarget} {
		go func() {
			response, err := tgt.do(ctx, spec)
			results <- namedOutcome{target: tgt, response: response, err: err}
		}()
	}
	var pair responsePair
	var requestErrors []string
	for range 2 {
		outcome := <-results
		if outcome.err != nil {
			requestErrors = append(requestErrors, outcome.target.name+": "+outcome.err.Error())
		}
		if outcome.target == r.ref {
			pair.Ref = outcome.response
		} else {
			pair.Go = outcome.response
		}
	}
	if len(requestErrors) != 0 {
		r.diverge(label, strings.Join(requestErrors, "; "))
		return pair
	}

	var problems []string
	if spec.WantStatus != 0 {
		if pair.Ref.Status != spec.WantStatus || pair.Go.Status != spec.WantStatus {
			problems = append(problems, fmt.Sprintf("expected status %d, got %s=%d %s=%d",
				spec.WantStatus, r.ref.name, pair.Ref.Status, r.goTarget.name, pair.Go.Status))
		}
	}
	if pair.Ref.Status != pair.Go.Status {
		problems = append(problems, fmt.Sprintf("status %s=%d %s=%d", r.ref.name, pair.Ref.Status, r.goTarget.name, pair.Go.Status))
	}
	if refType, goType := mediaType(pair.Ref.Header.Get("Content-Type")), mediaType(pair.Go.Header.Get("Content-Type")); refType != goType {
		problems = append(problems, fmt.Sprintf("Content-Type %s=%q %s=%q", r.ref.name, refType, r.goTarget.name, goType))
	}
	for _, header := range []string{"Retry-After", "WWW-Authenticate"} {
		refPresent, goPresent := pair.Ref.Header.Get(header) != "", pair.Go.Header.Get(header) != ""
		if refPresent != goPresent {
			problems = append(problems, fmt.Sprintf("%s presence %s=%t %s=%t", header, r.ref.name, refPresent, r.goTarget.name, goPresent))
		}
	}
	if refCookie, goCookie := cookieShape(pair.Ref), cookieShape(pair.Go); !reflect.DeepEqual(refCookie, goCookie) {
		problems = append(problems, fmt.Sprintf("Set-Cookie shape %s=%v %s=%v", r.ref.name, refCookie, r.goTarget.name, goCookie))
	}

	for _, bind := range spec.Binds {
		for _, item := range []struct {
			target   *target
			response *wireResponse
		}{{r.ref, &pair.Ref}, {r.goTarget, &pair.Go}} {
			value, ok := jsonPath(item.response.JSON, bind.Path)
			if !ok {
				problems = append(problems, fmt.Sprintf("%s response missing bind path %s", item.target.name, bind.Path))
				continue
			}
			text, ok := value.(string)
			if !ok || text == "" {
				problems = append(problems, fmt.Sprintf("%s bind path %s is not a non-empty string (%T)", item.target.name, bind.Path, value))
				continue
			}
			if err := item.target.bind(bind.Placeholder, text); err != nil {
				problems = append(problems, err.Error())
			}
		}
	}

	switch {
	case spec.Frames:
		refFrames, refErr := decodeDownloadFrames(pair.Ref.Body)
		goFrames, goErr := decodeDownloadFrames(pair.Go.Body)
		if refErr != nil || goErr != nil {
			problems = append(problems, fmt.Sprintf("frame decode %s=%v %s=%v", r.ref.name, refErr, r.goTarget.name, goErr))
		} else if !reflect.DeepEqual(normalizeFrames(refFrames, r.ref), normalizeFrames(goFrames, r.goTarget)) {
			problems = append(problems, fmt.Sprintf("binary frames differ %s=%v %s=%v", r.ref.name, summarizeFrames(refFrames), r.goTarget.name, summarizeFrames(goFrames)))
		}
	case pair.Ref.JSON != nil || pair.Go.JSON != nil:
		for _, item := range []struct {
			name  string
			value any
		}{{r.ref.name, pair.Ref.JSON}, {r.goTarget.name, pair.Go.JSON}} {
			for _, issue := range validateTimestamps(item.value, r.startedAt) {
				problems = append(problems, item.name+" "+issue)
			}
		}
		refJSON := normalizeJSON(pair.Ref.JSON, r.ref, r.startedAt)
		goJSON := normalizeJSON(pair.Go.JSON, r.goTarget, r.startedAt)
		if !reflect.DeepEqual(refJSON, goJSON) {
			problems = append(problems, fmt.Sprintf("JSON differs %s=%s %s=%s", r.ref.name, compactJSON(refJSON), r.goTarget.name, compactJSON(goJSON)))
		}
		if spec.CheckJSON != nil {
			for _, item := range []struct {
				name  string
				value any
			}{{r.ref.name, pair.Ref.JSON}, {r.goTarget.name, pair.Go.JSON}} {
				for _, issue := range spec.CheckJSON(item.value) {
					problems = append(problems, item.name+" "+issue)
				}
			}
		}
	case !bytes.Equal(pair.Ref.Body, pair.Go.Body):
		problems = append(problems, fmt.Sprintf("body differs %s=%s %s=%s", r.ref.name, preview(pair.Ref.Body), r.goTarget.name, preview(pair.Go.Body)))
	}

	if len(problems) == 0 {
		pair.OK = true
		r.result.Matched++
		fmt.Printf("PASS  %s\n", label)
	} else {
		r.diverge(label, strings.Join(problems, "; "))
	}
	return pair
}

func jsonInt(value any, path string) (int64, bool) {
	raw, ok := jsonPath(value, path)
	if !ok {
		return 0, false
	}
	switch typed := raw.(type) {
	case json.Number:
		n, err := typed.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(typed, 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func validateTimestamps(value any, startedAt time.Time) []string {
	var issues []string
	var walk func(any, string, string)
	walk = func(current any, path, key string) {
		switch typed := current.(type) {
		case map[string]any:
			for childKey, child := range typed {
				childPath := childKey
				if path != "" {
					childPath = path + "." + childKey
				}
				walk(child, childPath, childKey)
			}
		case []any:
			for index, child := range typed {
				walk(child, fmt.Sprintf("%s.%d", path, index), key)
			}
		case string:
			if !strings.HasSuffix(key, "_at") && !strings.HasSuffix(key, "At") {
				return
			}
			parsed, err := time.Parse(time.RFC3339Nano, typed)
			if err != nil {
				issues = append(issues, fmt.Sprintf("timestamp %s is not RFC3339: %q", path, typed))
				return
			}
			if parsed.Before(startedAt.Add(-10*time.Second)) || parsed.After(time.Now().Add(10*time.Second)) {
				issues = append(issues, fmt.Sprintf("timestamp %s is outside run window: %q", path, typed))
			}
		}
	}
	walk(value, "", "")
	return issues
}

func (r *runner) diverge(label, problem string) {
	r.result.Divergences = append(r.result.Divergences, label+": "+problem)
	fmt.Printf("DIFF  %s: %s\n", label, problem)
}

func (t *target) do(ctx context.Context, spec requestSpec) (wireResponse, error) {
	path := t.render(spec.Path)
	body := []byte(t.render(string(spec.Body)))
	request, err := http.NewRequestWithContext(ctx, spec.Method, t.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return wireResponse{}, err
	}
	if spec.ContentType != "" {
		request.Header.Set("Content-Type", spec.ContentType)
	}
	for key, value := range spec.Headers {
		request.Header.Set(key, t.render(value))
	}
	if spec.Auth != "" {
		request.Header.Set("Authorization", "Bearer "+t.render(spec.Auth))
	}
	if spec.Cookie != "" {
		request.AddCookie(&http.Cookie{Name: "session", Value: t.render(spec.Cookie)})
	}
	response, err := t.client.Do(request)
	if err != nil {
		return wireResponse{}, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return wireResponse{}, err
	}
	result := wireResponse{Status: response.StatusCode, Header: response.Header.Clone(), Body: data}
	if mediaType(response.Header.Get("Content-Type")) == "application/json" && len(bytes.TrimSpace(data)) != 0 {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if err := decoder.Decode(&result.JSON); err != nil {
			return result, fmt.Errorf("decoding JSON response: %w (body %s)", err, preview(data))
		}
	}
	return result, nil
}

func (t *target) render(value string) string {
	keys := slices.SortedFunc(maps.Keys(t.identities), longestFirst)
	for _, key := range keys {
		value = strings.ReplaceAll(value, key, t.identities[key])
	}
	return value
}

func (t *target) bind(placeholder, actual string) error {
	if old, exists := t.identities[placeholder]; exists && old != actual {
		return fmt.Errorf("%s placeholder %s changed from %q to %q", t.name, placeholder, old, actual)
	}
	if old, exists := t.reverse[actual]; exists && old != placeholder {
		return fmt.Errorf("%s value %q is already bound to %s", t.name, actual, old)
	}
	t.identities[placeholder] = actual
	t.reverse[actual] = placeholder
	return nil
}

func decodeStrict(data []byte) any {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil
	}
	return value
}

func normalizeJSON(value any, target *target, startedAt time.Time) any {
	var walk func(any, string, string) any
	walk = func(current any, path, key string) any {
		switch typed := current.(type) {
		case map[string]any:
			out := make(map[string]any, len(typed))
			for childKey, child := range typed {
				childPath := childKey
				if path != "" {
					childPath = path + "." + childKey
				}
				out[childKey] = walk(child, childPath, childKey)
			}
			return out
		case []any:
			out := make([]any, len(typed))
			for index, child := range typed {
				childPath := strconv.Itoa(index)
				if path != "" {
					childPath = path + "." + childPath
				}
				out[index] = walk(child, childPath, key)
			}
			return out
		case string:
			if normalized := normalizeIdentityString(typed, target); normalized != typed {
				return normalized
			}
			if strings.HasSuffix(key, "_at") || strings.HasSuffix(key, "At") {
				if parsed, err := time.Parse(time.RFC3339Nano, typed); err == nil && parsed.After(startedAt.Add(-10*time.Second)) && parsed.Before(time.Now().Add(10*time.Second)) {
					return "<timestamp>"
				}
			}
			return typed
		default:
			return current
		}
	}
	return walk(value, "", "")
}

func normalizeIdentityString(value string, target *target) string {
	if placeholder, ok := target.reverse[value]; ok {
		return placeholder
	}
	actuals := slices.SortedFunc(maps.Keys(target.reverse), longestFirst)
	for _, actual := range actuals {
		value = strings.ReplaceAll(value, actual, target.reverse[actual])
	}
	return value
}

// longestFirst orders strings by descending length so that a replacement
// never rewrites part of a longer string that contains it.
func longestFirst(a, b string) int {
	return cmp.Compare(len(b), len(a))
}

func jsonPath(value any, path string) (any, bool) {
	current := value
	for part := range strings.SplitSeq(path, ".") {
		switch typed := current.(type) {
		case map[string]any:
			var ok bool
			current, ok = typed[part]
			if !ok {
				return nil, false
			}
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(typed) {
				return nil, false
			}
			current = typed[index]
		default:
			return nil, false
		}
	}
	return current, true
}

func mediaType(value string) string {
	result, _, err := mime.ParseMediaType(value)
	if err != nil {
		return value
	}
	return result
}

// cookieShape summarizes every parseable Set-Cookie header without its value.
// Unparseable headers are skipped, as http.Response.Cookies does.
func cookieShape(response wireResponse) []string {
	var shapes []string
	for _, line := range response.Header.Values("Set-Cookie") {
		cookie, err := http.ParseSetCookie(line)
		if err != nil {
			continue
		}
		maxAge := "none"
		if cookie.MaxAge > 0 {
			maxAge = "positive"
		} else if cookie.MaxAge < 0 {
			maxAge = "delete"
		}
		shapes = append(shapes, fmt.Sprintf("%s:path=%s:max-age=%s:http-only=%t:secure=%t:same-site=%d", cookie.Name, cookie.Path, maxAge, cookie.HttpOnly, cookie.Secure, cookie.SameSite))
	}
	slices.Sort(shapes)
	return shapes
}

func compactJSON(value any) string {
	data, _ := json.Marshal(value)
	return preview(data)
}

func preview(data []byte) string {
	data = bytes.TrimSpace(data)
	if len(data) > 600 {
		return fmt.Sprintf("%q…(%d bytes)", data[:600], len(data))
	}
	return fmt.Sprintf("%q", data)
}
