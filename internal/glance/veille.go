package glance

// Three small server-side routes for the "Récap IA — Veille tech" dashboard
// widget (config in Gloweet/gitops-demo, apps/base/glance/config.yaml).
// Glance's own client-side JS replaces widget content via `innerHTML` even
// on first page load (see static/js/page.js, fetchPageContent), which never
// executes embedded <script> tags — so real interactivity (a click that
// persists state, a search box) has to live here, in the backend, rather
// than in a custom-api template. Plain links and forms still work fine
// (normal browser navigation), which is what these routes are for.
//
// All three ride on whatever auth already protects this Glance instance
// (e.g. an Authentik forward-auth Traefik middleware in front of the whole
// host) — no auth code here.
//
// Digest storage: Gloweet/the-writer, digests/ (private repo). Every read goes
// through the Contents API when VEILLE_GITHUB_TOKEN is set — raw answers 404
// for a private repo, and is CDN-cached anyway. Writing (cadence control,
// regeneration dispatch) needs a token with Contents:write and Actions:write
// on that repo, from VEILLE_GITHUB_TOKEN.
// The Actions API is also queried to expose an in-progress generation run as
// "generating_since" in /veille/data.
//
// /veille/step and /veille/regenerate additionally force any custom-api
// widget fed by /veille/data to refresh on the next page content fetch, so
// the change is visible right after the redirect back instead of whenever
// the widget's cache would have expired.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	veilleDefaultRepo       = "Gloweet/the-writer"
	veilleDefaultBranch     = "main"
	veilleDefaultConfigPath = "digests/config.json"
)

var veilleAllowedSteps = map[string]bool{"1": true, "2": true, "3": true, "7": true}
var veilleDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

var veilleHTTPClient = &http.Client{Timeout: 10 * time.Second}

func veilleEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func veilleRepo() string   { return veilleEnv("VEILLE_REPO", veilleDefaultRepo) }
func veilleBranch() string { return veilleEnv("VEILLE_BRANCH", veilleDefaultBranch) }

func veilleRawURL(repo, branch, path string) string {
	return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s", repo, branch, path)
}

// --- digest schema ---------------------------------------------------------

type veilleRun struct {
	T    string `json:"t,omitempty"`
	Cite int    `json:"cite,omitempty"`
}

type veilleSection struct {
	Name       string        `json:"name"`
	Paragraphs [][]veilleRun `json:"paragraphs"`
}

type veilleSource struct {
	N     int    `json:"n"`
	Title string `json:"title"`
	URL   string `json:"url"`
	Feed  string `json:"feed"`
}

type veilleEntry struct {
	Date     string          `json:"date"`
	Label    string          `json:"label"`
	Title    string          `json:"title"`
	Sections []veilleSection `json:"sections"`
	Sources  []veilleSource  `json:"sources"`
}

type veilleIndexEntry struct {
	Date  string `json:"date"`
	Label string `json:"label"`
	Title string `json:"title"`
}

type veilleIndex struct {
	Entries []veilleIndexEntry `json:"entries"`
}

type veilleLatest struct {
	Entries []veilleEntry `json:"entries"`
}

type veilleConfig struct {
	StepDays int `json:"step_days"`
}

// veilleData is what GET /veille/data returns: latest.json's entries plus
// the current cadence, merged server-side so the custom-api widget (a
// single-URL fetch) can render the cadence buttons' selected state and a
// "last gen." timestamp without Glance needing to fetch two URLs itself.
// GeneratingSince ("2006-01-02T15:04:05Z", empty when idle) lets the widget
// show a "generation in progress" state instead of the stale last-gen date.
type veilleData struct {
	StepDays        int           `json:"step_days"`
	UpdatedAt       string        `json:"updated_at"`
	Entries         []veilleEntry `json:"entries"`
	GeneratingSince string        `json:"generating_since,omitempty"`
}

const veilleTimeLayout = "2006-01-02T15:04:05Z"

func veilleFetchJSON(url string, out any) error {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	resp, err := veilleHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d for %s", resp.StatusCode, url)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func veilleFetchGitHubAPI(url, token string, out any) error {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := veilleHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d for %s", resp.StatusCode, url)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// veilleFetchRepoJSON reads a digest file from the repository. The digest repo
// is private, so a token is required in practice: raw.githubusercontent.com
// answers 404 without one. When the token is set every read goes through the
// Contents API, which also sidesteps raw's CDN staleness; raw stays as the
// fallback for a local run without a token.
func veilleFetchRepoJSON(repo, branch, path string, out any) error {
	token := os.Getenv("VEILLE_GITHUB_TOKEN")
	if token == "" {
		return veilleFetchJSON(veilleRawURL(repo, branch, path), out)
	}

	var file struct {
		Content string `json:"content"`
	}
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/contents/%s?ref=%s", repo, path, branch)
	if err := veilleFetchGitHubAPI(apiURL, token, &file); err != nil {
		return err
	}

	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return err
	}
	return json.Unmarshal(decoded, out)
}

// veilleFetchConfig reads digests/config.json. Freshness matters right after
// a cadence change: raw.githubusercontent.com is CDN-cached and can lag the
// Contents API write by minutes, so when a token is available the config is
// read through the API (never stale), falling back to raw otherwise.
func veilleFetchConfig(repo, branch, path string) (veilleConfig, error) {
	cfg := veilleConfig{StepDays: 1}

	token := os.Getenv("VEILLE_GITHUB_TOKEN")
	if token == "" {
		err := veilleFetchJSON(veilleRawURL(repo, branch, path), &cfg)
		return cfg, err
	}

	var file struct {
		Content string `json:"content"`
	}
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/contents/%s?ref=%s", repo, path, branch)
	if err := veilleFetchGitHubAPI(apiURL, token, &file); err != nil {
		return cfg, err
	}

	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(decoded, &cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// veilleActiveRunSince reports when the currently active (queued or running)
// workflow run started. ok is false when the API couldn't be queried (no
// token, insufficient permissions, network) — callers then fall back to the
// in-memory trigger record.
func veilleActiveRunSince(repo, workflow, branch string) (since time.Time, ok bool) {
	token := os.Getenv("VEILLE_GITHUB_TOKEN")
	if token == "" {
		return time.Time{}, false
	}

	var runs struct {
		WorkflowRuns []struct {
			Status       string    `json:"status"`
			CreatedAt    time.Time `json:"created_at"`
			RunStartedAt time.Time `json:"run_started_at"`
		} `json:"workflow_runs"`
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/runs?branch=%s&per_page=5", repo, workflow, branch)
	if err := veilleFetchGitHubAPI(url, token, &runs); err != nil {
		return time.Time{}, false
	}

	// Runs come back newest first; anything not "completed" is still active
	// (queued, in_progress, waiting, ...).
	for _, run := range runs.WorkflowRuns {
		if run.Status == "completed" {
			continue
		}
		if !run.RunStartedAt.IsZero() {
			return run.RunStartedAt, true
		}
		return run.CreatedAt, true
	}
	return time.Time{}, true
}

// In-memory record of the last successful manual regeneration. Bridges the
// few seconds between a workflow_dispatch and the run showing up in the
// Actions API, and acts as a fallback when the API isn't readable.
var veilleRegenMu sync.Mutex
var veilleRegenTriggeredAt time.Time

func veilleNoteRegenTriggered() {
	veilleRegenMu.Lock()
	veilleRegenTriggeredAt = time.Now()
	veilleRegenMu.Unlock()
}

func veilleRegenTriggeredWithin(d time.Duration) (time.Time, bool) {
	veilleRegenMu.Lock()
	defer veilleRegenMu.Unlock()
	if veilleRegenTriggeredAt.IsZero() || time.Since(veilleRegenTriggeredAt) > d {
		return time.Time{}, false
	}
	return veilleRegenTriggeredAt, true
}

// veilleGeneratingSince reports when the current digest generation started,
// "" when idle. The Actions API is authoritative once the dispatched run is
// visible; the in-memory record only covers the dispatch→API lag (a run that
// already finished must not keep showing as generating) or a total API
// outage.
func veilleGeneratingSince(repo, branch string) string {
	workflow := veilleEnv("VEILLE_WORKFLOW_FILE", "veille-summary.yaml")

	since, apiOK := veilleActiveRunSince(repo, workflow, branch)
	if apiOK {
		if !since.IsZero() {
			return since.UTC().Format(veilleTimeLayout)
		}
		if triggeredAt, ok := veilleRegenTriggeredWithin(2 * time.Minute); ok {
			return triggeredAt.UTC().Format(veilleTimeLayout)
		}
		return ""
	}
	if triggeredAt, ok := veilleRegenTriggeredWithin(15 * time.Minute); ok {
		return triggeredAt.UTC().Format(veilleTimeLayout)
	}
	return ""
}

// veilleInvalidateDataWidgets forces every custom-api widget fed by
// /veille/data to refresh on the next page content fetch, so a cadence change
// or a manual regeneration shows up right after the redirect back instead of
// whenever the widget's cache would have expired.
func (a *application) veilleInvalidateDataWidgets() {
	for _, p := range a.slugToPage {
		p.mu.Lock()
		for _, w := range p.HeadWidgets {
			veilleMarkDataWidgetStale(w)
		}
		for c := range p.Columns {
			for _, w := range p.Columns[c].Widgets {
				veilleMarkDataWidgetStale(w)
			}
		}
		p.mu.Unlock()
	}
}

func veilleMarkDataWidgetStale(w widget) {
	switch v := w.(type) {
	case *groupWidget:
		for _, nested := range v.Widgets {
			veilleMarkDataWidgetStale(nested)
		}
		return
	case *splitColumnWidget:
		for _, nested := range v.Widgets {
			veilleMarkDataWidgetStale(nested)
		}
		return
	}

	cw, ok := w.(*customAPIWidget)
	if !ok || cw.CustomAPIRequest == nil {
		return
	}
	url := strings.SplitN(cw.URL, "?", 2)[0]
	if !strings.HasSuffix(url, "/veille/data") {
		return
	}
	cw.nextUpdate = time.Now().Add(-time.Second)
}

// --- shared page chrome ------------------------------------------------

const veillePageCSS = `
body{background:var(--color-background);color:var(--color-text-base);font-family:Inter,-apple-system,"Segoe UI",Roboto,sans-serif;line-height:1.6;padding:20px;max-width:760px;margin:0 auto}
a{color:var(--color-primary)}
a:visited{color:var(--color-primary)}
.veille-page sup{font-size:.72em;margin:0 1px}
.veille-page sup a{text-decoration:none}
.veille-page .veille-section{margin-top:16px;margin-bottom:4px;text-transform:uppercase;font-size:.85em;opacity:.8}
.veille-page .veille-label{opacity:.7;margin-bottom:10px}
.veille-page .veille-back{display:inline-block;margin-bottom:16px}
.veille-search-form{margin-bottom:20px}
.veille-search-form input{width:100%;padding:8px;font-size:1em;background:var(--color-widget-content-border);color:inherit;border:none;border-radius:4px}
.veille-results li{margin-bottom:8px}
`

func (a *application) veillePageHead(w http.ResponseWriter, title string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><title>%s</title>`+
		`<link rel="stylesheet" href="%s"><style>%s</style></head><body class="veille-page">`,
		template.HTMLEscapeString(title), a.StaticAssetPath("css/bundle.css"), veillePageCSS)
}

func veillePageFoot(w http.ResponseWriter) {
	fmt.Fprint(w, `</body></html>`)
}

var veilleEntryTemplate = template.Must(template.New("veille-entry").Parse(`
<div class="size-h4 color-highlight">{{ .Title }}</div>
<div class="veille-label size-h6">{{ .Label }}</div>
{{ range .Sections }}
{{ if .Name }}<div class="veille-section size-h6 color-highlight">{{ .Name }}</div>{{ end }}
{{ range .Paragraphs }}
<p>{{ range . }}{{ if .Cite }}<sup><a class="color-primary-if-not-visited" href="#src-{{ .Cite }}">{{ .Cite }}</a></sup>{{ else }}{{ .T }}{{ end }}{{ end }}</p>
{{ end }}
{{ end }}
{{ if .Sources }}
<div class="size-h6 color-base" style="margin-top:10px">Sources</div>
<ol class="list list-gap-2">
{{ range .Sources }}<li id="src-{{ .N }}"><a class="color-primary-if-not-visited" href="{{ .URL }}" target="_blank" rel="noreferrer">{{ .Title }}</a> <span class="color-base size-h6">· {{ .Feed }}</span></li>{{ end }}
</ol>
{{ end }}
`))

// --- /veille/step/{n} --------------------------------------------------

func (a *application) handleVeilleStep(w http.ResponseWriter, r *http.Request) {
	n := r.PathValue("n")
	if !veilleAllowedSteps[n] {
		http.Error(w, "invalid step (must be 1, 2, 3 or 7)", http.StatusBadRequest)
		return
	}

	token := os.Getenv("VEILLE_GITHUB_TOKEN")
	if token == "" {
		http.Error(w, "veille cadence control is not configured (VEILLE_GITHUB_TOKEN unset)", http.StatusServiceUnavailable)
		return
	}

	repo := veilleRepo()
	branch := veilleBranch()
	path := veilleEnv("VEILLE_CONFIG_PATH", veilleDefaultConfigPath)
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/contents/%s?ref=%s", repo, path, branch)

	getReq, _ := http.NewRequest("GET", apiURL, nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getReq.Header.Set("Accept", "application/vnd.github+json")
	getResp, err := veilleHTTPClient.Do(getReq)
	if err != nil {
		http.Error(w, "fetching current config: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(getResp.Body)
		http.Error(w, fmt.Sprintf("fetching current config: status %d: %s", getResp.StatusCode, string(body)), http.StatusBadGateway)
		return
	}
	var current struct {
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(getResp.Body).Decode(&current); err != nil {
		http.Error(w, "decoding current config: "+err.Error(), http.StatusBadGateway)
		return
	}

	newContent := fmt.Sprintf("{\n \"step_days\": %s\n}\n", n)
	putBody, _ := json.Marshal(map[string]any{
		"message": fmt.Sprintf("chore(veille): set cadence to %s day(s)", n),
		"content": base64.StdEncoding.EncodeToString([]byte(newContent)),
		"sha":     current.SHA,
		"branch":  branch,
	})
	putReq, _ := http.NewRequest("PUT", fmt.Sprintf("https://api.github.com/repos/%s/contents/%s", repo, path), bytes.NewReader(putBody))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Accept", "application/vnd.github+json")
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := veilleHTTPClient.Do(putReq)
	if err != nil {
		http.Error(w, "updating config: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(putResp.Body)
		http.Error(w, fmt.Sprintf("updating config: status %d: %s", putResp.StatusCode, string(body)), http.StatusBadGateway)
		return
	}

	a.veilleInvalidateDataWidgets()

	redirectTo := r.Header.Get("Referer")
	if redirectTo == "" {
		redirectTo = a.Config.Server.BaseURL + "/feeds"
	}
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

// --- /veille/search ------------------------------------------------------

func (a *application) handleVeilleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	repo, branch := veilleRepo(), veilleBranch()

	a.veillePageHead(w, "Recherche — Veille tech")
	fmt.Fprintf(w, `<a class="veille-back" href="%s/feeds">&larr; Retour</a>`, a.Config.Server.BaseURL)
	fmt.Fprint(w, `<form class="veille-search-form" method="GET" action="search">`+
		`<input type="text" name="q" placeholder="Rechercher dans les récaps…" value="`+template.HTMLEscapeString(q)+`" autofocus></form>`)

	if q == "" {
		fmt.Fprint(w, `<p class="color-base">Tapez un terme puis Entrée.</p>`)
		veillePageFoot(w)
		return
	}

	needle := strings.ToLower(q)
	matched := map[string]veilleIndexEntry{}

	var index veilleIndex
	if err := veilleFetchRepoJSON(repo, branch, "digests/index.json", &index); err == nil {
		for _, e := range index.Entries {
			if strings.Contains(strings.ToLower(e.Title), needle) {
				matched[e.Date] = e
			}
		}
	}

	var latest veilleLatest
	if err := veilleFetchRepoJSON(repo, branch, "digests/latest.json", &latest); err == nil {
		for _, e := range latest.Entries {
			if _, ok := matched[e.Date]; ok {
				continue
			}
			if veilleEntryMatches(e, needle) {
				matched[e.Date] = veilleIndexEntry{Date: e.Date, Label: e.Label, Title: e.Title}
			}
		}
	}

	if len(matched) == 0 {
		fmt.Fprint(w, `<p class="color-base">Aucun résultat.</p>`)
		veillePageFoot(w)
		return
	}

	dates := make([]string, 0, len(matched))
	for d := range matched {
		dates = append(dates, d)
	}
	// newest first
	for i := 0; i < len(dates); i++ {
		for j := i + 1; j < len(dates); j++ {
			if dates[j] > dates[i] {
				dates[i], dates[j] = dates[j], dates[i]
			}
		}
	}

	fmt.Fprint(w, `<ul class="veille-results list">`)
	for _, d := range dates {
		e := matched[d]
		fmt.Fprintf(w, `<li><a class="color-primary-if-not-visited" href="%s/veille/digest/%s">%s — %s</a></li>`,
			a.Config.Server.BaseURL, template.HTMLEscapeString(e.Date), template.HTMLEscapeString(e.Date), template.HTMLEscapeString(e.Title))
	}
	fmt.Fprint(w, `</ul>`)
	veillePageFoot(w)
}

func veilleEntryMatches(e veilleEntry, needle string) bool {
	if strings.Contains(strings.ToLower(e.Title), needle) {
		return true
	}
	for _, sec := range e.Sections {
		if strings.Contains(strings.ToLower(sec.Name), needle) {
			return true
		}
		for _, para := range sec.Paragraphs {
			for _, run := range para {
				if run.T != "" && strings.Contains(strings.ToLower(run.T), needle) {
					return true
				}
			}
		}
	}
	for _, src := range e.Sources {
		if strings.Contains(strings.ToLower(src.Title), needle) || strings.Contains(strings.ToLower(src.Feed), needle) {
			return true
		}
	}
	return false
}

// --- /veille/digest/{date} -----------------------------------------------

func (a *application) handleVeilleDigest(w http.ResponseWriter, r *http.Request) {
	date := r.PathValue("date")
	if !veilleDatePattern.MatchString(date) {
		http.Error(w, "invalid date", http.StatusBadRequest)
		return
	}

	var entry veilleEntry
	path := fmt.Sprintf("digests/%s.json", date)
	if err := veilleFetchRepoJSON(veilleRepo(), veilleBranch(), path, &entry); err != nil {
		a.veillePageHead(w, "Récap introuvable")
		fmt.Fprintf(w, `<a class="veille-back" href="%s/feeds">&larr; Retour</a><p class="color-base">Aucun récap pour le %s.</p>`,
			a.Config.Server.BaseURL, template.HTMLEscapeString(date))
		veillePageFoot(w)
		return
	}

	a.veillePageHead(w, entry.Title)
	fmt.Fprintf(w, `<a class="veille-back" href="%s/feeds">&larr; Retour</a>`, a.Config.Server.BaseURL)
	_ = veilleEntryTemplate.Execute(w, entry)
	veillePageFoot(w)
}

// --- /veille/data ----------------------------------------------------------

func (a *application) handleVeilleData(w http.ResponseWriter, r *http.Request) {
	repo, branch := veilleRepo(), veilleBranch()

	cfg, _ := veilleFetchConfig(repo, branch, veilleEnv("VEILLE_CONFIG_PATH", veilleDefaultConfigPath))

	var latest veilleLatest
	if err := veilleFetchRepoJSON(repo, branch, "digests/latest.json", &latest); err != nil {
		http.Error(w, "fetching digests: "+err.Error(), http.StatusBadGateway)
		return
	}

	updatedAt := ""
	if len(latest.Entries) > 0 {
		updatedAt = latest.Entries[0].Date
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(veilleData{
		StepDays:        cfg.StepDays,
		UpdatedAt:       updatedAt,
		Entries:         latest.Entries,
		GeneratingSince: veilleGeneratingSince(repo, branch),
	})
}

// --- /veille/regenerate ------------------------------------------------

func (a *application) handleVeilleRegenerate(w http.ResponseWriter, r *http.Request) {
	token := os.Getenv("VEILLE_GITHUB_TOKEN")
	if token == "" {
		http.Error(w, "veille regenerate is not configured (VEILLE_GITHUB_TOKEN unset)", http.StatusServiceUnavailable)
		return
	}

	repo := veilleRepo()
	workflow := veilleEnv("VEILLE_WORKFLOW_FILE", "veille-summary.yaml")
	branch := veilleBranch()

	body, _ := json.Marshal(map[string]any{"ref": branch})
	req, _ := http.NewRequest("POST",
		fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/dispatches", repo, workflow),
		bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := veilleHTTPClient.Do(req)
	if err != nil {
		http.Error(w, "triggering regeneration: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		http.Error(w, fmt.Sprintf("triggering regeneration: status %d: %s", resp.StatusCode, string(respBody)), http.StatusBadGateway)
		return
	}

	veilleNoteRegenTriggered()
	a.veilleInvalidateDataWidgets()

	redirectTo := r.Header.Get("Referer")
	if redirectTo == "" {
		redirectTo = a.Config.Server.BaseURL + "/feeds"
	}
	http.Redirect(w, r, redirectTo, http.StatusFound)
}
