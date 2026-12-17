/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package util

import (
	"math"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"k8s.io/klog/v2"
)

// The media weighting environment variables. Only the prompt text builder reads them.
const (
	// envMediaWeightImage, envMediaWeightAudio and envMediaWeightVideo set the share of the
	// prefix-match score that one image_url, audio_url or video_url part of a chat message
	// takes when it is the request's only media, in [0, 0.95]. 0, the default, leaves that
	// part type matched as plain text.
	envMediaWeightImage = "AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_IMAGE"
	envMediaWeightAudio = "AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_AUDIO"
	envMediaWeightVideo = "AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_VIDEO"
	// envMediaURLSortQuery sorts the query parameters of a weighted media URL by name before
	// it is matched. Defaults to true.
	envMediaURLSortQuery = "AIBRIX_PREFIX_CACHE_MEDIA_URL_SORT_QUERY"
	// envMediaURLDropQuery drops the whole query string of a weighted media URL before it is
	// matched. Defaults to false.
	envMediaURLDropQuery = "AIBRIX_PREFIX_CACHE_MEDIA_URL_DROP_QUERY"
)

// maxMediaWeight caps a media part's share of the match score, so the text before it always
// counts for something.
const maxMediaWeight = 0.95

// MediaURLOptions tunes NormalizeMediaURL.
type MediaURLOptions struct {
	// SortQuery sorts the query parameters by name. Parameters with the same name keep their
	// order, since a server may read repeated values as a list.
	SortQuery bool
	// DropQuery drops the whole query string. It merges URLs whose query selects different
	// content, such as a resize width, so it is for deployments that know their media URLs.
	DropQuery bool
}

// mediaWeightsFromEnv reads the media part weights. A part type with no weight is left out.
func mediaWeightsFromEnv() map[string]float64 {
	weights := make(map[string]float64, 3)
	for typ, name := range map[string]string{
		"image_url": envMediaWeightImage,
		"audio_url": envMediaWeightAudio,
		"video_url": envMediaWeightVideo,
	} {
		if w := parseMediaWeight(name, os.Getenv(name)); w > 0 {
			weights[typ] = w
		}
	}
	return weights
}

// parseMediaWeight reads one weight. An unset, malformed, negative or non-finite value is 0, and
// a value past maxMediaWeight is capped there; both are logged.
func parseMediaWeight(name, value string) float64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	w, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(w) || math.IsInf(w, 0) || w < 0 {
		klog.Warningf("invalid %s=%q, media weighting for this part type is off", name, value)
		return 0
	}
	if w > maxMediaWeight {
		klog.Warningf("%s=%q is above %v, using %v", name, value, maxMediaWeight, maxMediaWeight)
		return maxMediaWeight
	}
	return w
}

// mediaURLOptionsFromEnv reads the URL normalization options.
func mediaURLOptionsFromEnv() MediaURLOptions {
	return MediaURLOptions{
		SortQuery: boolFromEnv(envMediaURLSortQuery, true),
		DropQuery: boolFromEnv(envMediaURLDropQuery, false),
	}
}

// boolFromEnv reads an optional boolean, keeping def when it is unset or malformed. It reads the
// environment directly: utils.LoadEnv warns when unset.
func boolFromEnv(name string, def bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return def
	}
	b, err := strconv.ParseBool(value)
	if err != nil {
		klog.Warningf("invalid %s=%q, using %v", name, value, def)
		return def
	}
	return b
}

// NormalizeMediaURL rewrites a media URL so the spellings of one resource that a server treats
// alike give one string, for matching only: the request forwarded to the engine keeps the URL as
// sent. It lower-cases the scheme and host, drops a trailing dot on the host, the default port
// and the fragment, and normalizes percent-encoding as RFC 3986 section 6.2.2 describes. In the
// query it drops the signature parameters of a signed URL from a provider it recognizes (see
// signingRules), only when that provider's signature is present, and sorts the rest when
// opts.SortQuery is set. Other parameters are kept: they may select different content. The
// scheme is kept, so http and https stay apart. A URL that does not parse, or has no scheme, is
// returned unchanged.
func NormalizeMediaURL(raw string, opts MediaURLOptions) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	b.WriteString(u.Scheme) // url.Parse lower-cases the scheme.
	b.WriteByte(':')
	if u.Host != "" || u.User != nil || strings.HasPrefix(raw[len(u.Scheme)+1:], "//") {
		b.WriteString("//")
		if u.User != nil {
			b.WriteString(u.User.String())
			b.WriteByte('@')
		}
		b.WriteString(normalizeHost(u))
	}
	b.WriteString(normalizePercentEncoding(u.EscapedPath()))
	if !opts.DropQuery && u.RawQuery != "" {
		if query := normalizeQuery(u.RawQuery, opts.SortQuery); query != "" {
			b.WriteByte('?')
			b.WriteString(query)
		}
	}
	return b.String()
}

// defaultPorts are the ports a scheme uses when the URL names none.
var defaultPorts = map[string]string{"http": "80", "https": "443"}

// normalizeHost lower-cases the host, drops a trailing dot and drops the scheme's default port.
func normalizeHost(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if port := u.Port(); port != "" && defaultPorts[u.Scheme] != port {
		return net.JoinHostPort(host, port) // Brackets an IPv6 literal.
	}
	if strings.Contains(host, ":") { // IPv6 literal; Hostname removed the brackets.
		return "[" + host + "]"
	}
	return host
}

// normalizePercentEncoding decodes percent-encoded unreserved characters (letters, digits and
// "-._~") and upper-cases the hex digits of every other escape. A malformed escape is copied.
func normalizePercentEncoding(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '%' || i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
			b.WriteByte(c)
			continue
		}
		v := unhex(s[i+1])<<4 | unhex(s[i+2])
		if isUnreserved(v) {
			b.WriteByte(v)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex(s[i+1]))
			b.WriteByte(upperHex(s[i+2]))
		}
		i += 2
	}
	return b.String()
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

func upperHex(c byte) byte {
	if 'a' <= c && c <= 'f' {
		return c - 'a' + 'A'
	}
	return c
}

func isUnreserved(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// signingRule recognizes the signature of one URL-signing scheme. When every marker parameter
// is present, the parameters in drop, which carry the credential, signature and expiry and
// change with every signing, are removed. Names compare case-insensitively.
type signingRule struct {
	markers []string
	drop    []string
}

// signingRules are the URL-signing schemes recognized. A parameter named like one of these on a
// URL without the scheme's markers, such as "st" as a video start time, is kept.
var signingRules = []signingRule{
	{ // AWS Signature Version 4 presigned URL (S3, and GCS in its interoperability mode).
		markers: []string{"X-Amz-Signature"},
		drop: []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires",
			"X-Amz-SignedHeaders", "X-Amz-Signature", "X-Amz-Security-Token"},
	},
	{ // AWS Signature Version 2 query authentication.
		markers: []string{"AWSAccessKeyId", "Signature"},
		drop:    []string{"AWSAccessKeyId", "Signature", "Expires", "X-Amz-Security-Token"},
	},
	{ // Google Cloud Storage V4 signed URL.
		markers: []string{"X-Goog-Signature"},
		drop: []string{"X-Goog-Algorithm", "X-Goog-Credential", "X-Goog-Date", "X-Goog-Expires",
			"X-Goog-SignedHeaders", "X-Goog-Signature"},
	},
	{ // Google Cloud Storage V2 signed URL.
		markers: []string{"GoogleAccessId", "Signature"},
		drop:    []string{"GoogleAccessId", "Expires", "Signature"},
	},
	{ // Amazon CloudFront signed URL.
		markers: []string{"Key-Pair-Id", "Signature"},
		drop:    []string{"Expires", "Policy", "Signature", "Key-Pair-Id"},
	},
	{ // Azure Storage shared access signature.
		markers: []string{"sig", "sv"},
		drop: []string{"sv", "ss", "srt", "sp", "se", "st", "spr", "sip", "si", "sr", "sdd", "sig",
			"skoid", "sktid", "skt", "ske", "sks", "skv", "saoid", "suoid", "scid", "ses"},
	},
}

// queryParam is one name=value pair of a query string, normalized.
type queryParam struct {
	name  string // decoded, for matching the signing rules
	value string // the pair as written to the result
}

// normalizeQuery normalizes the percent-encoding of each parameter, drops the signature
// parameters of a recognized signing scheme and sorts the rest by name when sort is set.
func normalizeQuery(rawQuery string, sort bool) string {
	parts := strings.Split(rawQuery, "&")
	params := make([]queryParam, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		part = normalizePercentEncoding(part)
		name, _, _ := strings.Cut(part, "=")
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = decoded
		}
		params = append(params, queryParam{name: name, value: part})
	}
	for _, rule := range signingRules {
		if !hasAllParams(params, rule.markers) {
			continue
		}
		params = slices.DeleteFunc(params, func(p queryParam) bool {
			return slices.ContainsFunc(rule.drop, func(d string) bool { return strings.EqualFold(d, p.name) })
		})
	}
	if sort {
		slices.SortStableFunc(params, func(a, b queryParam) int { return strings.Compare(a.name, b.name) })
	}
	var b strings.Builder
	b.Grow(len(rawQuery))
	for i, p := range params {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.value)
	}
	return b.String()
}

func hasAllParams(params []queryParam, names []string) bool {
	for _, name := range names {
		if !slices.ContainsFunc(params, func(p queryParam) bool { return strings.EqualFold(p.name, name) }) {
			return false
		}
	}
	return true
}
