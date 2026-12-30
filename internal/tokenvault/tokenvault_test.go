package tokenvault

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var key = []byte("0123456789abcdef-test-key")

func TestID_DeterministicAndScoped(t *testing.T) {
	a := ID(key, "tenant-1", "alice@example.com")
	assert.Len(t, a, idLen)
	assert.Equal(t, a, ID(key, "tenant-1", "alice@example.com"), "the same value must be the same token every time")
	assert.NotEqual(t, a, ID(key, "tenant-2", "alice@example.com"), "another tenant must not share a token")
	assert.NotEqual(t, a, ID(key, "tenant-1", "bob@example.com"))
	assert.NotEqual(t, a, ID([]byte("another-key-of-enough-length"), "tenant-1", "alice@example.com"), "the token must depend on the key")
	// Tenant and value do not run together.
	assert.NotEqual(t, ID(key, "ab", "c"), ID(key, "a", "bc"))
}

func TestFormat_MatchesTheTokenPattern(t *testing.T) {
	for kind, want := range map[string]string{
		"email":        "[email:tk",
		"Credit-Card":  "[credit_card:tk",
		"":             "[pii:tk",
		"123":          "[pii:tk",
		"phone number": "[phone_number:tk",
	} {
		tok := Format(kind, ID(key, "t", "v"))
		assert.True(t, strings.HasPrefix(tok, want), "%q → %q", kind, tok)
		assert.True(t, tokenRE.MatchString(tok), tok)
		assert.Equal(t, tok, tokenRE.FindString(tok))
		assert.LessOrEqual(t, len(tok), maxTokenLen)
	}
}

func restorer() (*Restorer, string, string) {
	a := Format("email", ID(key, "t", "alice@example.com"))
	b := Format("ssn", ID(key, "t", "123-45-6789"))
	return NewRestorer(map[string]string{a: "alice@example.com", b: "123-45-6789"}), a, b
}

func TestRestorer_String(t *testing.T) {
	r, a, b := restorer()
	assert.Equal(t, "to alice@example.com and 123-45-6789, twice alice@example.com",
		r.String("to "+a+" and "+b+", twice "+a))
	// A token this request did not mint stays a token.
	other := Format("email", ID(key, "t", "someone@else.com"))
	assert.Equal(t, "x "+other, r.String("x "+other))
	assert.Equal(t, "no tokens [here] at all", r.String("no tokens [here] at all"))

	var none *Restorer
	assert.True(t, none.Empty())
	assert.Equal(t, "x "+a, none.String("x "+a))
	assert.Nil(t, NewRestorer(nil))
}

func TestRestorer_JSONStringEscapes(t *testing.T) {
	tok := Format("pii", ID(key, "t", `a "quoted"\ value`))
	r := NewRestorer(map[string]string{tok: "a \"quoted\"\\ value\n"})
	got := r.JSONString(`{"note":"` + tok + `"}`)
	var doc map[string]string
	require.NoError(t, json.Unmarshal([]byte(got), &doc), got)
	assert.Equal(t, "a \"quoted\"\\ value\n", doc["note"])
}

// Whatever way the text is cut into pieces, the stream restores to the same
// result as the whole, and never emits part of a token.
func TestStream_AnySplitRestoresTheSame(t *testing.T) {
	r, a, b := restorer()
	whole := "Dear " + a + ", your number " + b + " [not a token] and [email:tk12] end " + a
	want := r.String(whole)
	for size := 1; size <= len(whole); size++ {
		st := r.Stream(false)
		var got strings.Builder
		for i := 0; i < len(whole); i += size {
			end := i + size
			if end > len(whole) {
				end = len(whole)
			}
			out := st.Write(whole[i:end])
			assert.NotContains(t, out, ":tk"+ID(key, "t", "alice@example.com"), "a token reached the caller (piece size %d)", size)
			got.WriteString(out)
		}
		got.WriteString(st.Flush())
		require.Equal(t, want, got.String(), "piece size %d", size)
	}
}

func TestStream_HoldsOnlyWhatCouldBeAToken(t *testing.T) {
	r, a, _ := restorer()
	st := r.Stream(false)
	assert.Equal(t, "plain text ", st.Write("plain text "))
	assert.Equal(t, "an [array] ", st.Write("an [array] "), "text that cannot become a token is not held")
	assert.Equal(t, "see ", st.Write("see "+a[:9]))
	assert.Equal(t, "alice@example.com.", st.Write(a[9:]+"."))
	assert.Equal(t, "", st.Flush())

	// A stream that ends inside a would-be token still delivers the text.
	st = r.Stream(false)
	assert.Equal(t, "end ", st.Write("end [email:tk12"))
	assert.Equal(t, "[email:tk12", st.Flush())

	var nilStream *Stream
	assert.Equal(t, "x", nilStream.Write("x"))
	assert.Equal(t, "", nilStream.Flush())
}

// fakeBunker is the two Databunker calls the vault uses.
type fakeBunker struct {
	mu      sync.Mutex
	records map[string]map[string]string
	posts   int
	gets    int
	fail    bool
}

func (f *fakeBunker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("X-Bunker-Token") != "root" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status":"error"}`))
		return
	}
	if f.fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/user":
		f.posts++
		var rec map[string]string
		_ = json.NewDecoder(r.Body).Decode(&rec)
		if _, dup := f.records[rec["login"]]; dup {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"status":"error","message":"duplicate index: login"}`))
			return
		}
		f.records[rec["login"]] = rec
		_, _ = w.Write([]byte(`{"status":"ok","token":"db-token"}`))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/user/login/"):
		f.gets++
		rec, ok := f.records[strings.TrimPrefix(r.URL.Path, "/v1/user/login/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","message":"not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "token": "db-token", "data": rec})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func TestDatabunker_PutThenGet(t *testing.T) {
	fb := &fakeBunker{records: map[string]map[string]string{}}
	srv := httptest.NewServer(fb)
	defer srv.Close()
	v, err := NewDatabunker(srv.URL+"/", "root", time.Second)
	require.NoError(t, err)
	ctx := context.Background()

	_, found, err := v.Get(ctx, "t1", "abc")
	require.NoError(t, err)
	assert.False(t, found)

	require.NoError(t, v.Put(ctx, "t1", "abc", "email", "alice@example.com"))
	got, found, err := v.Get(ctx, "t1", "abc")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "alice@example.com", got)

	// The record is found by its login and holds the value under `value`, so
	// Databunker does not index it as an email.
	rec := fb.records["t1.abc"]
	assert.Equal(t, "alice@example.com", rec["value"])
	assert.Empty(t, rec["email"])
	assert.Equal(t, "t1", rec["tenant_id"])

	// Another tenant's token of the same id is a different record.
	_, found, _ = v.Get(ctx, "t2", "abc")
	assert.False(t, found)

	// Storing again costs no round trip and is not an error.
	posts, gets := fb.posts, fb.gets
	require.NoError(t, v.Put(ctx, "t1", "abc", "email", "alice@example.com"))
	assert.Equal(t, posts, fb.posts)
	assert.Equal(t, gets, fb.gets)

	// A second process that finds the record already there does not write.
	v2, _ := NewDatabunker(srv.URL, "root", time.Second)
	require.NoError(t, v2.Put(ctx, "t1", "abc", "email", "alice@example.com"))
	assert.Equal(t, posts, fb.posts)
}

func TestDatabunker_FailuresAreErrorsWithoutTheValue(t *testing.T) {
	fb := &fakeBunker{records: map[string]map[string]string{}, fail: true}
	srv := httptest.NewServer(fb)
	defer srv.Close()
	v, _ := NewDatabunker(srv.URL, "root", time.Second)
	err := v.Put(context.Background(), "t1", "abc", "email", "alice@example.com")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "alice@example.com")

	// A wrong key is a failed store, never a silent success.
	fb.fail = false
	bad, _ := NewDatabunker(srv.URL, "wrong", time.Second)
	err = bad.Put(context.Background(), "t1", "abc", "email", "alice@example.com")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "alice@example.com")
	assert.Empty(t, fb.records)

	// Unreachable.
	srv.Close()
	err = v.Put(context.Background(), "t1", "zzz", "email", "alice@example.com")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "alice@example.com")

	_, err = NewDatabunker("", "k", 0)
	assert.Error(t, err)
	_, err = NewDatabunker("http://x", "", 0)
	assert.Error(t, err)
}
