/*
 * JioSaavn audio fallback adapted from the AloneX fallback implementation.
 * Uses the public JioSaavn API; no API key is required.
 */
package platforms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	PlatformJioSaavn state.PlatformName = "JioSaavn"
)

type JioSaavnPlatform struct{ client *http.Client }

var jioNoise = regexp.MustCompile(`(?i)\b(full\s+song|official|video|audio|lyrics?|hd|4k|mv|visualizer|lofi|reverb|slowed)\b`)
var jioBrackets = regexp.MustCompile(`(\([^)]*\)|\[[^\]]*\]|\{[^}]*\})`)
var jioSpaces = regexp.MustCompile(`\s+`)

func init()                                                             { Register(5, &JioSaavnPlatform{client: &http.Client{Timeout: 25 * time.Second}}) }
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
	for _, q := range queries {
		items, err := p.search(ctx, q)
		if err != nil {
			gologging.DebugF("[JioSaavn] search failed for %q: %v", q, err)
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
				continue
			}
			more, _ := details["more_info"].(map[string]any)
			dur := intValue(more["duration"])
			if dur == 0 {
				dur = intValue(details["duration"])
			}
			if track.Duration > 0 && dur > 0 {
				delta := track.Duration - dur
				if delta < 0 {
					delta = -delta
				}
				if delta > 20 && float64(delta) > float64(track.Duration)*0.20 {
					continue
				}
			}
			encrypted := strAt(more, "encrypted_media_url")
			if encrypted == "" {
				encrypted = strAt(details, "encrypted_media_url")
			}
			if encrypted == "" {
				continue
			}
			stream, err := p.authURL(ctx, encrypted)
			if err != nil || stream == "" {
				continue
			}
			path, err := p.downloadConvert(ctx, stream, track)
			if err == nil {
				gologging.InfoF("[JioSaavn] fallback audio downloaded for %q", track.Title)
				return path, nil
			}
		}
	}
	return "", errors.New("no playable JioSaavn match found")
}

func jioQueries(title string) []string {
	cleaned := jioBrackets.ReplaceAllString(title, " ")
	cleaned = jioNoise.ReplaceAllString(cleaned, " ")
	cleaned = strings.NewReplacer("|", " ", "_", " ", "-", " ", "–", " ", "—", " ", "•", " ").Replace(cleaned)
	cleaned = strings.TrimSpace(jioSpaces.ReplaceAllString(cleaned, " "))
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
	add(cleaned)
	words := strings.Fields(cleaned)
	if len(words) > 3 {
		add(strings.Join(words[:3], " "))
	}
	return out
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
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/124.0 Safari/537.36")
	req.Header.Set("Referer", "https://www.jiosaavn.com/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("JioSaavn HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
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
func (p *JioSaavnPlatform) authURL(ctx context.Context, encrypted string) (string, error) {
	v := url.Values{"__call": {"song.generateAuthToken"}, "api_version": {"4"}, "_format": {"json"}, "ctx": {"web6dot0"}, "_marker": {"0"}}
	for _, bitrate := range []string{"320", "128"} {
		form := url.Values{"url": {encrypted}, "bitrate": {bitrate}}
		var d map[string]any
		if err := p.api(ctx, http.MethodPost, v, form, &d); err == nil {
			if s := strAt(d, "auth_url"); s != "" {
				return s, nil
			}
		}
	}
	return "", errors.New("could not resolve JioSaavn stream URL")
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
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("stream HTTP %d", resp.StatusCode)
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
			if e.Error() == "EOF" {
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
