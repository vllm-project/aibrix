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
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/constants"
)

func TestNormalizeMediaURL(t *testing.T) {
	sorted := MediaURLOptions{SortQuery: true}
	for _, tc := range []struct {
		name, in, want string
		opts           MediaURLOptions
	}{
		{name: "already normal", in: "https://cdn.example.com/a.jpg", want: "https://cdn.example.com/a.jpg", opts: sorted},
		{name: "scheme and host case", in: "HTTPS://CDN.Example.COM/A.jpg", want: "https://cdn.example.com/A.jpg", opts: sorted},
		{name: "default https port", in: "https://cdn.example.com:443/a.jpg", want: "https://cdn.example.com/a.jpg", opts: sorted},
		{name: "default http port", in: "http://cdn.example.com:80/a.jpg", want: "http://cdn.example.com/a.jpg", opts: sorted},
		{name: "other port kept", in: "https://cdn.example.com:8443/a.jpg", want: "https://cdn.example.com:8443/a.jpg", opts: sorted},
		{name: "http and https stay apart", in: "http://cdn.example.com/a.jpg", want: "http://cdn.example.com/a.jpg", opts: sorted},
		{name: "trailing dot on host", in: "https://cdn.example.com./a.jpg", want: "https://cdn.example.com/a.jpg", opts: sorted},
		{name: "fragment dropped", in: "https://cdn.example.com/a.jpg#frag", want: "https://cdn.example.com/a.jpg", opts: sorted},
		{name: "unreserved escape decoded", in: "https://cdn.example.com/%61%2Djpg", want: "https://cdn.example.com/a-jpg", opts: sorted},
		{name: "reserved escape upper-cased", in: "https://cdn.example.com/a%2fb.jpg", want: "https://cdn.example.com/a%2Fb.jpg", opts: sorted},
		{name: "non-ASCII encoded", in: "https://cdn.example.com/café.jpg", want: "https://cdn.example.com/caf%C3%A9.jpg", opts: sorted},
		{name: "non-ASCII lower hex", in: "https://cdn.example.com/caf%c3%a9.jpg", want: "https://cdn.example.com/caf%C3%A9.jpg", opts: sorted},
		{name: "IPv6 host default port", in: "https://[::1]:443/a.jpg", want: "https://[::1]/a.jpg", opts: sorted},
		{name: "IPv6 host other port", in: "https://[::1]:8080/a.jpg", want: "https://[::1]:8080/a.jpg", opts: sorted},
		{name: "query sorted", in: "https://x.com/a.jpg?w=512&fmt=jpg", want: "https://x.com/a.jpg?fmt=jpg&w=512", opts: sorted},
		{name: "query order kept unsorted", in: "https://x.com/a.jpg?w=512&fmt=jpg", want: "https://x.com/a.jpg?w=512&fmt=jpg"},
		{name: "repeated names keep order", in: "https://x.com/a?b=2&a=1&b=1", want: "https://x.com/a?a=1&b=2&b=1", opts: sorted},
		{name: "query dropped on opt-in", in: "https://x.com/a.jpg?w=512", want: "https://x.com/a.jpg", opts: MediaURLOptions{DropQuery: true}},
		{name: "content parameters kept", in: "https://x.com/a.jpg?width=256", want: "https://x.com/a.jpg?width=256", opts: sorted},
		{
			name: "AWS SigV4 signature dropped",
			in:   "https://b.s3.amazonaws.com/a.jpg?versionId=7&X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AK%2F20261217&X-Amz-Date=20261217T100000Z&X-Amz-Expires=900&X-Amz-SignedHeaders=host&X-Amz-Signature=ab12",
			want: "https://b.s3.amazonaws.com/a.jpg?versionId=7", opts: sorted,
		},
		{
			name: "AWS-like names kept without a signature",
			in:   "https://x.com/a.jpg?X-Amz-Date=1",
			want: "https://x.com/a.jpg?X-Amz-Date=1", opts: sorted,
		},
		{
			name: "AWS SigV2 signature dropped",
			in:   "https://b.s3.amazonaws.com/a.jpg?AWSAccessKeyId=AK&Expires=1734400000&Signature=abc%3D",
			want: "https://b.s3.amazonaws.com/a.jpg", opts: sorted,
		},
		{
			name: "GCS V4 signature dropped",
			in:   "https://storage.googleapis.com/b/a.jpg?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=sa&X-Goog-Date=20261217T100000Z&X-Goog-Expires=900&X-Goog-SignedHeaders=host&X-Goog-Signature=ff",
			want: "https://storage.googleapis.com/b/a.jpg", opts: sorted,
		},
		{
			name: "GCS V2 signature dropped",
			in:   "https://storage.googleapis.com/b/a.jpg?GoogleAccessId=sa&Expires=1&Signature=abc",
			want: "https://storage.googleapis.com/b/a.jpg", opts: sorted,
		},
		{
			name: "CloudFront signature dropped",
			in:   "https://d111.cloudfront.net/a.jpg?Expires=1&Signature=abc&Key-Pair-Id=K2",
			want: "https://d111.cloudfront.net/a.jpg", opts: sorted,
		},
		{
			name: "Azure SAS dropped",
			in:   "https://acct.blob.core.windows.net/c/a.jpg?sv=2022-11-02&ss=b&srt=o&sp=r&se=2026-12-18T00%3A00%3A00Z&st=2026-12-17T00%3A00%3A00Z&spr=https&sig=abc%3D",
			want: "https://acct.blob.core.windows.net/c/a.jpg", opts: sorted,
		},
		{
			name: "Azure-like short names kept without a signature",
			in:   "https://video.example.com/watch?id=123&st=10",
			want: "https://video.example.com/watch?id=123&st=10", opts: sorted,
		},
		{name: "relative reference unchanged", in: "images/a.jpg", want: "images/a.jpg", opts: sorted},
		{name: "unparsable unchanged", in: "https://x.com/%zz", want: "https://x.com/%zz", opts: sorted},
		{name: "file URL", in: "file:///data/A.jpg", want: "file:///data/A.jpg", opts: sorted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeMediaURL(tc.in, tc.opts))
		})
	}
}

func TestParseMediaWeight(t *testing.T) {
	for in, want := range map[string]float64{
		"":      0.5,
		" \t ":  0.5,
		"0":     0,
		"0.25":  0.25,
		" 0.5 ": 0.5,
		"0.95":  0.95,
		"0.99":  maxMediaWeight,
		"1":     maxMediaWeight,
		"-0.1":  0,
		"NaN":   0,
		"Inf":   0,
		"-Inf":  0,
		"abc":   0,
	} {
		assert.Equal(t, want, parseMediaWeight("TEST_WEIGHT", in, 0.5), "input %q", in)
	}
}

func TestMediaWeightsFromEnv(t *testing.T) {
	t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "false")
	t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "false")
	defaults := map[string]float64{"image_url": 0.90, "audio_url": 0.90, "video_url": 0.90}
	for _, tc := range []struct {
		name   string
		values map[string]string
		want   map[string]float64
	}{
		{name: "unset defaults", want: defaults},
		{
			name:   "empty defaults",
			values: map[string]string{envMediaWeightImage: "", envMediaWeightAudio: "", envMediaWeightVideo: ""},
			want:   defaults,
		},
		{
			name:   "whitespace defaults",
			values: map[string]string{envMediaWeightImage: " ", envMediaWeightAudio: "\t", envMediaWeightVideo: "\n"},
			want:   defaults,
		},
		{
			name:   "overrides",
			values: map[string]string{envMediaWeightImage: "0.1", envMediaWeightAudio: "0.2", envMediaWeightVideo: "0.3"},
			want:   map[string]float64{"image_url": 0.1, "audio_url": 0.2, "video_url": 0.3},
		},
		{
			name:   "one type disabled",
			values: map[string]string{envMediaWeightImage: "0"},
			want:   map[string]float64{"audio_url": 0.90, "video_url": 0.90},
		},
		{
			name:   "all types disabled",
			values: map[string]string{envMediaWeightImage: "0", envMediaWeightAudio: "0", envMediaWeightVideo: "0"},
			want:   map[string]float64{},
		},
		{
			name:   "invalid values stay disabled",
			values: map[string]string{envMediaWeightImage: "bogus", envMediaWeightAudio: "-0.1", envMediaWeightVideo: "NaN"},
			want:   map[string]float64{},
		},
		{
			name:   "oversized values capped",
			values: map[string]string{envMediaWeightImage: "1", envMediaWeightAudio: "2", envMediaWeightVideo: "0.99"},
			want:   map[string]float64{"image_url": 0.95, "audio_url": 0.95, "video_url": 0.95},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{envMediaWeightImage, envMediaWeightAudio, envMediaWeightVideo} {
				value, set := tc.values[name]
				t.Setenv(name, value)
				if !set {
					require.NoError(t, os.Unsetenv(name))
				}
			}
			assert.Equal(t, tc.want, mediaWeightsFromEnv())
		})
	}
}

func TestMediaWeightsFromEnv_RemoteTokenizer(t *testing.T) {
	t.Setenv(envMediaWeightImage, "")
	t.Setenv(envMediaWeightAudio, "")
	t.Setenv(envMediaWeightVideo, "")
	for _, tc := range []struct {
		remote, kvSync string
		weighted       bool
	}{
		{remote: "", kvSync: "", weighted: true},
		{remote: "false", kvSync: "false", weighted: true},
		{remote: "true", kvSync: "", weighted: false},
		{remote: "", kvSync: "true", weighted: false}, // KV event sync turns the remote tokenizer on
		{remote: "yes", kvSync: "", weighted: true},   // malformed: the router keeps its default too
	} {
		t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, tc.remote)
		t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, tc.kvSync)
		if tc.weighted {
			assert.Equal(t, map[string]float64{"image_url": 0.90, "audio_url": 0.90, "video_url": 0.90},
				mediaWeightsFromEnv(), "remote=%q kvSync=%q", tc.remote, tc.kvSync)
		} else {
			assert.Empty(t, mediaWeightsFromEnv(), "remote=%q kvSync=%q: the router tokenizes remotely", tc.remote, tc.kvSync)
		}
	}
}

func TestMediaURLOptionsFromEnv(t *testing.T) {
	assert.Equal(t, MediaURLOptions{SortQuery: true}, mediaURLOptionsFromEnv())
	t.Setenv(envMediaURLSortQuery, "false")
	t.Setenv(envMediaURLDropQuery, "true")
	assert.Equal(t, MediaURLOptions{DropQuery: true}, mediaURLOptionsFromEnv())
}

func TestNormalizeMediaURL_AzureLookalikes(t *testing.T) {
	sorted := MediaURLOptions{SortQuery: true}
	// A CDN with its own "sig", "sv" and "st": st is a start time and must keep the URLs apart.
	a := NormalizeMediaURL("https://cdn.example.com/video.mp4?sig=abc&sv=1&st=10", sorted)
	b := NormalizeMediaURL("https://cdn.example.com/video.mp4?sig=xyz&sv=1&st=60", sorted)
	assert.Equal(t, "https://cdn.example.com/video.mp4?sig=abc&st=10&sv=1", a)
	assert.NotEqual(t, a, b)
	// Azure's markers without an expiry, or with a service version that is not a date, are kept.
	assert.Equal(t, "https://x.com/a.jpg?sig=abc&sv=2022-11-02",
		NormalizeMediaURL("https://x.com/a.jpg?sv=2022-11-02&sig=abc", sorted))
	assert.Equal(t, "https://x.com/a.jpg?se=2026&sig=abc&sv=v2",
		NormalizeMediaURL("https://x.com/a.jpg?sv=v2&se=2026&sig=abc", sorted))
}

func TestNormalizeMediaURL_Bounded(t *testing.T) {
	sorted := MediaURLOptions{SortQuery: true}
	huge := "https://x.com/a.jpg?" + strings.Repeat("a=b&", 1<<18) // 1 MiB of parameters
	assert.Equal(t, huge, NormalizeMediaURL(huge, sorted), "a URL past the cap is matched as sent")
	assert.Zero(t, testing.AllocsPerRun(10, func() { _ = NormalizeMediaURL(huge, sorted) }))

	// Just under the cap, empty parameters cost nothing.
	amps := "https://x.com/a.jpg?" + strings.Repeat("&", maxNormalizedURLBytes-len("https://x.com/a.jpg?"))
	require.Len(t, amps, maxNormalizedURLBytes)
	assert.LessOrEqual(t, testing.AllocsPerRun(10, func() { _ = NormalizeMediaURL(amps, sorted) }), float64(8))
}
