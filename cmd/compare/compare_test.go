package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestStrictJSONDistinguishesStringAndNumber(t *testing.T) {
	number := decodeStrict([]byte(`{"version":3}`))
	stringValue := decodeStrict([]byte(`{"version":"3"}`))
	if reflect.DeepEqual(number, stringValue) {
		t.Fatal("strict JSON comparison treated a string and number as equal")
	}
	got, _ := jsonPath(number, "version")
	if _, ok := got.(json.Number); !ok {
		t.Fatalf("number decoded as %T, want json.Number", got)
	}
}

func TestPullLimitProblems(t *testing.T) {
	objects := make([]any, 1000)
	value := map[string]any{
		"objects": objects, "hasMore": true, "nextCursor": json.Number("1000"),
	}
	if problems := pullLimitProblems(value); len(problems) != 0 {
		t.Fatalf("valid pull page problems: %v", problems)
	}
	value["hasMore"] = false
	if problems := pullLimitProblems(value); len(problems) != 1 {
		t.Fatalf("invalid pull page problems: %v", problems)
	}
}

func TestNormalizeIdentityStringHandlesCompositeKeys(t *testing.T) {
	target := &target{name: "test", identities: map[string]string{}, reverse: map[string]string{}}
	if err := target.bind(phUserA, "11111111-1111-1111-1111-111111111111"); err != nil {
		t.Fatal(err)
	}
	key := "11111111-1111-1111-1111-111111111111/22222222-2222-2222-2222-222222222222"
	want := phUserA + "/22222222-2222-2222-2222-222222222222"
	if got := normalizeIdentityString(key, target); got != want {
		t.Fatalf("normalizeIdentityString() = %q, want %q", got, want)
	}
}

func TestDownloadFrameRoundTrip(t *testing.T) {
	body := []byte{0, 3, 'k', 'e', 'y', 0, 0, 0, 0, 3, 'o', 'n', 'e'}
	frames, err := decodeDownloadFrames(body)
	if err != nil {
		t.Fatal(err)
	}
	want := []downloadFrame{{Key: "key", Status: 0, Blob: []byte("one")}}
	if !reflect.DeepEqual(frames, want) {
		t.Fatalf("frames = %#v, want %#v", frames, want)
	}
}

// A key present on only one side must be a divergence even when the other
// side's lookup of that key would read as the zero value.
func TestSSECheckpointsMatchRequiresIdenticalKeys(t *testing.T) {
	if sseCheckpointsMatch(map[string]int64{"a": 0}, map[string]int64{"b": 5}, nil, nil) {
		t.Fatal("checkpoints with different keys matched")
	}
	if sseCheckpointsMatch(map[string]int64{"a": 5}, map[string]int64{"a": 6}, nil, nil) {
		t.Fatal("checkpoints with different versions matched")
	}
	if sseCheckpointsMatch(map[string]int64{"a": 5}, map[string]int64{"a": 5}, errors.New("closed"), nil) {
		t.Fatal("checkpoint with a subscriber error matched")
	}
	if !sseCheckpointsMatch(map[string]int64{"a": 5}, map[string]int64{"a": 5}, nil, nil) {
		t.Fatal("identical checkpoints did not match")
	}
}

func TestCookieShape(t *testing.T) {
	header := http.Header{}
	header.Add("Set-Cookie", "session=new; Path=/; HttpOnly; SameSite=Lax")
	header.Add("Set-Cookie", "session=old; Path=/; Max-Age=0; HttpOnly; SameSite=Lax")
	header.Add("Set-Cookie", "remember=1; Path=/app; Max-Age=60; Secure")
	header.Add("Set-Cookie", "not a cookie")
	want := []string{
		"remember:path=/app:max-age=positive:http-only=false:secure=true:same-site=0",
		"session:path=/:max-age=delete:http-only=true:secure=false:same-site=2",
		"session:path=/:max-age=none:http-only=true:secure=false:same-site=2",
	}
	if got := cookieShape(wireResponse{Header: header}); !reflect.DeepEqual(got, want) {
		t.Fatalf("cookieShape() = %q, want %q", got, want)
	}
}

func TestValidateTimestamps(t *testing.T) {
	now := time.Now().UTC()
	if issues := validateTimestamps(map[string]any{"created_at": now.Format(time.RFC3339Nano)}, now); len(issues) != 0 {
		t.Fatalf("valid timestamp issues: %v", issues)
	}
	if issues := validateTimestamps(map[string]any{"created_at": "yesterday-ish"}, now); len(issues) != 1 {
		t.Fatalf("invalid timestamp issues: %v", issues)
	}
}
