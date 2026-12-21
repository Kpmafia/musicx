/*
 * JioSaavn audio fallback adapted from the AloneX fallback implementation.
 * Uses the public JioSaavn API directly; no API key or third-party wrapper is required.
 */
package platforms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Laky-64/gologging"
	"github.com/amarnathcjd/gogram/telegram"
	state "main/internal/core/models"
)

const (
	jioAPI                              = "https://www.jiosaavn.com/api.php"
	jioOrigin                           = "https://www.jiosaavn.com"
	jioReferer                          = "https://www.jiosaavn.com/"
	jioUserAgent                        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36"
	PlatformJioSaavn state.PlatformName = "JioSaavn"
)

type JioSaavnPlatform struct{ client *http.Client }

var jioNoise = regexp.MustCompile(`(?i)\b(full\s+song|official|video|audio|lyrics?|hd|4k|mv|visualizer|lofi|reverb|slowed)\b`)
var jioBrackets = regexp.MustCompile(`(\([^)]*\)|\[[^\]]*\]|\{[^}]*\})`)
var jioSpaces = regexp.MustCompile(`\s+`)

func init() {
	Register(5, &JioSaavnPlatform{client: &http.Client{Timeout: 25 * time.Second}})
}

func (p *JioSaavnPlatform) Name() state.PlatformName                    { return PlatformJioSaavn }
func (p *JioSaavnPlatform) CanSearch() bool                             { return false }
func (p *JioSaavnPlatform) Search(string, bool) ([]*state.Track, error) { return nil, nil }
func (p *JioSaavnPlatform) CanGetTracks(string) bool                    { return false }
func (p *JioSaavnPlatform) GetTracks(string, bool) ([]*state.Track, error) {
	return nil, errors.New("JioSaavn is an audio fallback only")
}
func (p *JioSaavnPlatform) CanDownload(source state.PlatformName) bool {
	return source == PlatformYouTube
}

func (p *JioSaavnPlatform) Download(ctx context.Context, track *state.Track, _ *telegram.NewMessage) (string, error) {
	if track == nil || track.Video {
		return "", errors.New("JioSaavn fallback supports audio only")
	}
	if cached := findFile(track); cached != "" {
		return cached, nil
	}
	queries := jioQueries(track.Title)
	if len(queries) == 0 {
		return "", errors.New("empty JioSaavn search query")
	}

	seen := map[string]bool{}
	var lastErr error

	// Primary: JioSaavn v4 search.getResults returns duration and encrypted_media_url directly.
	for _, q := range queries {
		items, err := p.searchResults(ctx, q)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", err
			}
			lastErr = err
			gologging.DebugF("[JioSaavn] search.getResults failed for %q: %v", q, err)
			continue
		}
		for _, item := range items {
			id := strAt(item, "id")
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			path, err := p.tryCandidate(ctx, id, item, track)
			if err == nil {
				gologging.InfoF("[JioSaavn] downloaded %q (id=%s) via search.getResults", track.Title, id)
				return path, nil
			}
			if errors.Is(err, context.Canceled) {
				return "", err
			}
			if !errors.Is(err, errJioSkipCandidate) {
				lastErr = err
				gologging.DebugF("[JioSaavn] candidate %s failed: %v", id, err)
			}
		}
	}

	// Secondary: autocomplete.get + webapi.get fallback for tracks not surfaced by search.getResults.
	for _, q := range queries {
		items, err := p.search(ctx, q)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", err
			}
			lastErr = err
			gologging.DebugF("[JioSaavn] autocomplete search failed for %q: %v", q, err)
			continue
		}
		for _, item := range items {
			id := strAt(item, "id")
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			details, err := p.details(ctx, item)
			if err != nil || details == nil {
				if errors.Is(err, context.Canceled) {
					return "", err
				}
				lastErr = err
				gologging.DebugF("[JioSaavn] song details failed for %q: %v", id, err)
				continue
			}
			path, err := p.tryCandidate(ctx, id, details, track)
			if err == nil {
				gologging.InfoF("[JioSaavn] downloaded %q (id=%s) via autocomplete", track.Title, id)
				return path, nil
			}
			if errors.Is(err, context.Canceled) {
				return "", err
			}
			if !errors.Is(err, errJioSkipCandidate) {
				lastErr = err
				gologging.DebugF("[JioSaavn] candidate %s failed: %v", id, err)
			}
		}
	}

	if lastErr != nil {
		return "", fmt.Errorf("no playable JioSaavn match found: %w", lastErr)
	}
	return "", errors.New("no playable JioSaavn match found")
}

var errJioSkipCandidate = errors.New("skipped JioSaavn candidate")

func (p *JioSaavnPlatform) tryCandidate(ctx context.Context, id string, details map[string]any, track *state.Track) (string, error) {
	more, _ := details["more_info"].(map[string]any)
	dur := intValue(more["duration"])
	if dur == 0 {
		dur = intValue(details["duration"])
	}
	if !jioDurationsClose(track.Duration, dur) {
		gologging.DebugF("[JioSaavn] skipped duration mismatch for %s (got=%ds want=%ds)", id, dur, track.Duration)
		return "", errJioSkipCandidate
	}
	encrypted := strAt(more, "encrypted_media_url")
	if encrypted == "" {
		encrypted = strAt(details, "encrypted_media_url")
	}
	if encrypted == "" {
		return "", errJioSkipCandidate
	}

	bitrates := []string{"128", "96"}
	if strings.EqualFold(strAt(more, "320kbps"), "true") || strings.EqualFold(strAt(details, "320kbps"), "true") {
		bitrates = []string{"320", "128", "96"}
	}

	var lastErr error
	for _, bitrate := range bitrates {
		stream, err := p.authURLForBitrate(ctx, encrypted, bitrate)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", err
			}
			lastErr = err
			gologging.DebugF("[JioSaavn] auth URL failed for %s (%skbps): %v", id, bitrate, err)
			continue
		}
		path, err := p.downloadConvert(ctx, stream, track)
		if err == nil {
			return path, nil
		}
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		lastErr = err
		gologging.DebugF("[JioSaavn] audio download failed for %s (%skbps): %v", id, bitrate, err)
	}
	if lastErr == nil {
		lastErr = errors.New("could not resolve JioSaavn stream URL")
	}
	return "", lastErr
}

func jioQueries(title string) []string {
	cleaned := jioBrackets.ReplaceAllString(title, " ")
	cleaned = jioNoise.ReplaceAllString(cleaned, " ")
	cleaned = strings.NewReplacer(
		"|", " ", "_", " ", "-", " ", "–", " ", "—", " ", "•", " ",
		",", " ", ":", " ", "/", " ", "\\", " ",
	).Replace(cleaned)

	// Deduplicate repeated tokens (e.g. "Parvati ... Parvati Parvati") while preserving order.
	rawWords := strings.Fields(cleaned)
	words := make([]string, 0, len(rawWords))
	seenWord := map[string]bool{}
	for _, w := range rawWords {
		k := strings.ToLower(w)
		if seenWord[k] {
			continue
		}
		seenWord[k] = true
		words = append(words, w)
	}

	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(jioSpaces.ReplaceAllString(s, " "))
		k := strings.ToLower(s)
		if s != "" && !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
	}

	add(strings.Join(words, " "))
	for _, limit := range []int{6, 4, 3} {
		if len(words) > limit {
			add(strings.Join(words[:limit], " "))
		}
	}
	return out
}

func setJioAPIHeaders(req *http.Request) {
	req.Header.Set("User-Agent", jioUserAgent)
	req.Header.Set("Referer", jioReferer)
	req.Header.Set("Origin", jioOrigin)
	req.Header.Set("Accept", "application/json, text/plain, */*")
}

// Akamai in front of saavncdn.com returns HTTP 403 unless Referer points to jiosaavn.com.
func setJioStreamHeaders(req *http.Request) {
	req.Header.Set("User-Agent", jioUserAgent)
	req.Header.Set("Referer", jioReferer)
	req.Header.Set("Origin", jioOrigin)
	req.Header.Set("Accept", "*/*")
}

func (p *JioSaavnPlatform) api(ctx context.Context, method string, params url.Values, form url.Values, dst any) error {
	u := jioAPI + "?" + params.Encode()
	var req *http.Request
	var err error
	if method == http.MethodPost {
		req, err = http.NewRequestWithContext(ctx, method, u, strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	} else {
		req, err = http.NewRequestWithContext(ctx, method, u, nil)
	}
	if err != nil {
		return err
	}
	setJioAPIHeaders(req)
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JioSaavn API HTTP %d (%s)", resp.StatusCode, readBodySnippet(resp.Body, 160))
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func jioDurationsClose(expected, actual int) bool {
	if expected <= 0 || actual <= 0 {
		return true
	}
	delta := expected - actual
	if delta < 0 {
		delta = -delta
	}
	return delta <= 20 || float64(delta) <= float64(expected)*0.20
}

func (p *JioSaavnPlatform) searchResults(ctx context.Context, q string) ([]map[string]any, error) {
	v := url.Values{
		"__call":      {"search.getResults"},
		"p":           {"1"},
		"q":           {q},
		"n":           {"5"},
		"_format":     {"json"},
		"_marker":     {"0"},
		"api_version": {"4"},
		"ctx":         {"web6dot0"},
	}
	var d map[string]any
	if err := p.api(ctx, http.MethodGet, v, nil, &d); err != nil {
		return nil, err
	}
	values, _ := d["results"].([]any)
	out := make([]map[string]any, 0, len(values))
	for _, x := range values {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (p *JioSaavnPlatform) search(ctx context.Context, q string) ([]map[string]any, error) {
	v := url.Values{"__call": {"autocomplete.get"}, "type": {"song"}, "limit": {"5"}, "query": {q}, "_format": {"json"}, "_marker": {"0"}, "cc": {"in"}, "includeMetaTags": {"1"}}
	var d map[string]any
	if err := p.api(ctx, http.MethodGet, v, nil, &d); err != nil {
		return nil, err
	}
	songs, _ := d["songs"].(map[string]any)
	data, _ := songs["data"].([]any)
	out := make([]map[string]any, 0, len(data))
	for _, x := range data {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (p *JioSaavnPlatform) details(ctx context.Context, item map[string]any) (map[string]any, error) {
	raw := strAt(item, "url")
	token := strings.Trim(strings.TrimSpace(raw), "/")
	if i := strings.LastIndex(token, "/"); i >= 0 {
		token = token[i+1:]
	}
	if token == "" {
		token = strAt(item, "id")
	}
	if token == "" {
		return nil, errors.New("missing song token")
	}
	v := url.Values{"__call": {"webapi.get"}, "type": {"song"}, "token": {token}, "includeMetaTags": {"0"}, "ctx": {"web6dot0"}, "api_version": {"4"}, "_format": {"json"}, "_marker": {"0"}}
	var d map[string]any
	if err := p.api(ctx, http.MethodGet, v, nil, &d); err != nil {
		return nil, err
	}
	if arr, ok := d["songs"].([]any); ok && len(arr) > 0 {
		if m, ok := arr[0].(map[string]any); ok {
			return m, nil
		}
	}
	if d["more_info"] != nil || d["encrypted_media_url"] != nil {
		return d, nil
	}
	return nil, errors.New("song details missing")
}

func (p *JioSaavnPlatform) authURLForBitrate(ctx context.Context, encrypted, bitrate string) (string, error) {
	v := url.Values{"__call": {"song.generateAuthToken"}, "api_version": {"4"}, "_format": {"json"}, "ctx": {"web6dot0"}, "_marker": {"0"}}
	form := url.Values{"url": {encrypted}, "bitrate": {bitrate}}
	var d map[string]any
	if err := p.api(ctx, http.MethodPost, v, form, &d); err != nil {
		return "", err
	}
	if s := strAt(d, "auth_url"); s != "" {
		return s, nil
	}
	return "", fmt.Errorf("missing auth_url for %skbps", bitrate)
}

func (p *JioSaavnPlatform) downloadConvert(ctx context.Context, stream string, track *state.Track) (string, error) {
	if err := os.MkdirAll("downloads", 0755); err != nil {
		return "", err
	}
	base := getPath(track, "mp3")
	tmp := filepath.Join("downloads", "audio_"+track.ID+".jiosaavn.tmp.m4a")
	_ = os.Remove(tmp)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stream, nil)
	if err != nil {
		return "", err
	}
	setJioStreamHeaders(req)

	// Music files can take longer than the short API lookup timeout.
	streamClient := &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			setJioStreamHeaders(r)
			return nil
		},
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		host := ""
		if parsed, parseErr := url.Parse(stream); parseErr == nil {
			host = parsed.Host
		}
		return "", fmt.Errorf(
			"stream HTTP %d (host=%s server=%q ct=%q body=%q)",
			resp.StatusCode,
			host,
			resp.Header.Get("Server"),
			resp.Header.Get("Content-Type"),
			readBodySnippet(resp.Body, 160),
		)
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/html") || strings.Contains(contentType, "application/json") {
		return "", fmt.Errorf("stream returned non-audio content type %q", contentType)
	}
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	_, copyErr := ioCopyContext(ctx, f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", closeErr
	}
	if !fileExists(tmp) {
		_ = os.Remove(tmp)
		return "", errors.New("empty JioSaavn audio")
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-i", tmp, "-vn", "-codec:a", "libmp3lame", "-b:a", "192k", base)
	if output, err := cmd.CombinedOutput(); err == nil && fileExists(base) {
		_ = os.Remove(tmp)
		return base, nil
	} else {
		gologging.DebugF("[JioSaavn] ffmpeg conversion failed: %s", strings.TrimSpace(string(output)))
		_ = os.Remove(base)
	}
	fallback := getPath(track, "m4a")
	if err := os.Rename(tmp, fallback); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return fallback, nil
}

func readBodySnippet(r io.Reader, limit int64) string {
	b, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil && len(b) == 0 {
		return ""
	}
	return strings.TrimSpace(jioSpaces.ReplaceAllString(string(b), " "))
}

func ioCopyContext(ctx context.Context, dst *os.File, src interface{ Read([]byte) (int, error) }) (int64, error) {
	buf := make([]byte, 128*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, e := src.Read(buf)
		if n > 0 {
			w, we := dst.Write(buf[:n])
			total += int64(w)
			if we != nil {
				return total, we
			}
			if w != n {
				return total, errors.New("short write")
			}
		}
		if e != nil {
			if errors.Is(e, io.EOF) {
				return total, nil
			}
			return total, e
		}
	}
}

func strAt(m map[string]any, k string) string { s, _ := m[k].(string); return strings.TrimSpace(s) }

func intValue(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	return 0
}
