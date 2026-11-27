package glance

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestVeilleMarkDataWidgetStale(t *testing.T) {
	future := time.Now().Add(time.Hour)
	newWidget := func(url string) *customAPIWidget {
		w := &customAPIWidget{CustomAPIRequest: &CustomAPIRequest{URL: url}}
		w.withCacheDuration(30 * time.Minute)
		w.nextUpdate = future
		return w
	}

	matching := newWidget("http://localhost:8080/veille/data")

	veilleMarkDataWidgetStale(matching)

	now := time.Now()
	if !matching.requiresUpdate(&now) {
		t.Error("expected /veille/data widget to require an update after invalidation")
	}

	nonMatching := newWidget("https://example.com/api")

	veilleMarkDataWidgetStale(nonMatching)

	if nonMatching.requiresUpdate(&now) {
		t.Error("expected unrelated widget to keep its cache schedule")
	}

	nested := newWidget("http://localhost:8080/veille/data")
	group := &groupWidget{}
	group.Widgets = widgets{nested}

	veilleMarkDataWidgetStale(group)

	if !nested.requiresUpdate(&now) {
		t.Error("expected /veille/data widget nested in a group to require an update after invalidation")
	}
}

func TestVeilleRegenTriggeredWithin(t *testing.T) {
	veilleRegenMu.Lock()
	veilleRegenTriggeredAt = time.Time{}
	veilleRegenMu.Unlock()

	if _, ok := veilleRegenTriggeredWithin(15 * time.Minute); ok {
		t.Error("expected no trigger recorded yet")
	}

	veilleNoteRegenTriggered()

	triggeredAt, ok := veilleRegenTriggeredWithin(15 * time.Minute)
	if !ok {
		t.Fatal("expected recent trigger to be reported")
	}
	if time.Since(triggeredAt) > time.Minute {
		t.Error("expected trigger timestamp to be roughly now")
	}

	if _, ok := veilleRegenTriggeredWithin(time.Nanosecond); ok {
		t.Error("expected old trigger to be outside a tiny window")
	}
}

// Without VEILLE_GITHUB_TOKEN the Actions API can't be queried, so
// veilleGeneratingSince relies solely on the in-memory trigger record.
func TestVeilleGeneratingSinceWithoutToken(t *testing.T) {
	t.Setenv("VEILLE_GITHUB_TOKEN", "")

	veilleRegenMu.Lock()
	veilleRegenTriggeredAt = time.Time{}
	veilleRegenMu.Unlock()

	if s := veilleGeneratingSince("owner/repo", "main"); s != "" {
		t.Errorf("expected empty generating_since with no trigger, got %q", s)
	}

	veilleNoteRegenTriggered()

	s := veilleGeneratingSince("owner/repo", "main")
	if s == "" {
		t.Fatal("expected generating_since after a manual trigger")
	}
	if _, err := time.Parse(veilleTimeLayout, s); err != nil {
		t.Errorf("generating_since %q doesn't match layout %s: %v", s, veilleTimeLayout, err)
	}
}

func TestVeilleEnrichEntry(t *testing.T) {
	entry := veilleEntry{
		Sections: []veilleSection{
			{Name: "Cinéma", Kind: "Cinema", Paragraphs: [][]veilleRun{
				{{T: "x"}, {Cite: 1}, {Q: "citation"}},
			}},
			{Name: "Autre", Kind: "nonsense", Paragraphs: [][]veilleRun{{{T: "y"}}}},
		},
		Sources: []veilleSource{{N: 1, Title: "T", URL: "https://example.com/a"}},
	}

	veilleEnrichEntry(&entry)

	if got := entry.Sections[0].Paragraphs[0][1].URL; got != "https://example.com/a" {
		t.Errorf("citation URL = %q, want source URL", got)
	}
	if got := entry.Sections[0].Kind; got != "cinema" {
		t.Errorf("kind = %q, want cinema", got)
	}
	if got := entry.Sections[1].Kind; got != "" {
		t.Errorf("unknown kind = %q, want empty", got)
	}
}

func TestVeilleEntryTemplateRendersNewMarkup(t *testing.T) {
	entry := veilleEntry{
		Title: "Titre",
		Label: "jeudi 26 novembre 2026",
		Sections: []veilleSection{{
			Name: "Cinéma", Kind: "cinema",
			Paragraphs: [][]veilleRun{
				{{T: "texte"}, {Cite: 1}},
				{{Q: "citation verbatim"}},
			},
		}},
		Sources: []veilleSource{{
			N: 1, Title: "Article", URL: "https://example.com/a",
			Feed: "Feed", Featured: true,
		}},
	}
	veilleEnrichEntry(&entry)

	var buf bytes.Buffer
	if err := veilleEntryTemplate.Execute(&buf, entry); err != nil {
		t.Fatal(err)
	}
	out := buf.String()

	for _, want := range []string{
		`href="https://example.com/a"`,
		`veille-kind-cinema`,
		`<blockquote class="veille-quote">citation verbatim</blockquote>`,
		`veille-src-featured`,
		`veille-cite`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered entry missing %q\n%s", want, out)
		}
	}
}
