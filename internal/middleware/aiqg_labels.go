package middleware

// TAS-Labels — free-form, caller-asserted request labels.
//
// Syntax (one header, or the same header repeated):
//
//	TAS-Labels: target_locale=fr-CA; content_type=course_text; risk=graded
//	TAS-Labels: channel=app
//
// Pairs are separated by ';' or ','. ',' is accepted because HTTP lets an
// intermediary fold repeated headers into one comma-joined value (RFC 9110
// §5.3), so a client that sends the header twice must parse the same either
// way. A value that needs a literal ';', ',', '=' or a non-ASCII character is
// percent-encoded (fr%2CCA); values are percent-decoded once.
//
// Validation is strict and a violation is a 400, never a silent drop:
//
//   - key:   ^[a-z][a-z0-9_]{0,39}$
//   - value: 1..128 characters after decoding, every rune printable
//     (unicode.IsPrint — no control characters, no tabs/newlines)
//   - at most 16 labels, no key repeated (within or across headers)
//   - the raw header bytes, all occurrences summed, at most 2048
//
// Why reject rather than drop-and-warn: labels are an explicit contract the
// caller chose to send, and the whole point of sending them is that the
// request is then findable by them. A dropped label produces a request that
// looks labelled to the caller and is invisible in every filter that uses
// the label — the failure is silent exactly where it matters. The gateway
// already 400s on a too-long TAS-Source-App for the same reason, so this
// follows precedent. Nothing here is prompt text, so labels are NOT scanned;
// the caps are what keep them metadata-sized.
//
// Labels land on both events as data.labels, a flat string→string object,
// in their own namespace — they can never overwrite a built-in field such as
// data.workflow or data.tenant_id. Readers that merge the two (the dashboard
// does `COALESCE(data.k, data.labels.k)`) give the built-in field precedence.

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// LabelsHeader is the request header carrying caller labels.
	LabelsHeader = "TAS-Labels"

	maxLabels         = 16
	maxLabelKeyLen    = 40
	maxLabelValueLen  = 128
	maxLabelsHeaderSz = 2048
)

var labelKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

// ErrLabelsInvalid wraps every TAS-Labels validation failure so callers can
// errors.Is on one sentinel; the wrapped message says which rule failed.
var ErrLabelsInvalid = errors.New("aiqg: TAS-Labels invalid")

func labelsErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrLabelsInvalid, fmt.Sprintf(format, args...))
}

// parseLabels reads every TAS-Labels occurrence on h. Returns (nil, nil) when
// the header is absent or carries only whitespace/separators.
//
// Error messages never echo a value, and echo a key only once it has passed
// the key pattern — so the 400 body cannot reflect arbitrary caller bytes.
func parseLabels(h http.Header) (map[string]string, error) {
	raws := h.Values(LabelsHeader)
	if len(raws) == 0 {
		return nil, nil
	}
	total := 0
	for _, r := range raws {
		total += len(r)
	}
	if total > maxLabelsHeaderSz {
		return nil, labelsErr("header exceeds %d bytes", maxLabelsHeaderSz)
	}

	out := make(map[string]string)
	pos := 0
	for _, raw := range raws {
		for _, pair := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == ',' }) {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			pos++
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				return nil, labelsErr("label #%d is not key=value", pos)
			}
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if !labelKeyRe.MatchString(k) {
				return nil, labelsErr("label #%d key must match [a-z][a-z0-9_]{0,%d}", pos, maxLabelKeyLen-1)
			}
			dv, err := url.PathUnescape(v)
			if err != nil {
				return nil, labelsErr("label %q value has a malformed percent-escape", k)
			}
			if dv == "" {
				return nil, labelsErr("label %q value is empty", k)
			}
			if !utf8.ValidString(dv) {
				return nil, labelsErr("label %q value is not valid UTF-8", k)
			}
			if utf8.RuneCountInString(dv) > maxLabelValueLen {
				return nil, labelsErr("label %q value exceeds %d characters", k, maxLabelValueLen)
			}
			for _, r := range dv {
				if !unicode.IsPrint(r) {
					return nil, labelsErr("label %q value contains a non-printable character", k)
				}
			}
			if _, dup := out[k]; dup {
				return nil, labelsErr("label %q is repeated", k)
			}
			if len(out) == maxLabels {
				return nil, labelsErr("more than %d labels", maxLabels)
			}
			out[k] = dv
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
