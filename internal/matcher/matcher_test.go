package matcher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hasElvin/notebook2trakt/internal/gemini"
	"github.com/hasElvin/notebook2trakt/internal/store"
	"github.com/hasElvin/notebook2trakt/internal/trakt"
)

func ip(v int) *int { return &v }

func mv(id, year int, title string, genres ...string) trakt.Movie {
	return trakt.Movie{Title: title, Year: year, IDs: trakt.IDs{Trakt: id}, Genres: genres}
}

// Real Trakt data observed on 2026-12-18 (IDs, years and result order).
var (
	greenMile   = mv(390, 1999, "The Green Mile")
	greenDoc    = mv(302991, 2000, "Walking the Mile: The Making of The Green Mile", "documentary")
	alive93     = mv(3885, 1993, "Alive")
	aliveHash   = mv(458103, 2020, "#Alive")
	onlyLovers  = mv(99920, 2013, "Only Lovers Left Alive")
	iAmAlive    = mv(102461, 2010, "I Am Alive: Surviving the Andes Plane Crash", "documentary")
	hp1         = mv(545, 2001, "Harry Potter and the Philosopher's Stone")
	hp2         = mv(546, 2002, "Harry Potter and the Chamber of Secrets")
	hp3         = mv(547, 2004, "Harry Potter and the Prisoner of Azkaban")
	hp4         = mv(548, 2005, "Harry Potter and the Goblet of Fire")
	hp5         = mv(549, 2007, "Harry Potter and the Order of the Phoenix")
	hp6         = mv(610, 2009, "Harry Potter and the Half-Blood Prince")
	hp7         = mv(7228, 2010, "Harry Potter and the Deathly Hallows: Part 1")
	hp8         = mv(7229, 2011, "Harry Potter and the Deathly Hallows: Part 2")
	sh2009      = mv(5706, 2009, "Sherlock Holmes")
	sh2011      = mv(41908, 2011, "Sherlock Holmes: A Game of Shadows")
	shYoung     = mv(6922, 1985, "Young Sherlock Holmes")
	sh2010      = mv(21507, 2010, "Sherlock Holmes") // The Asylum's film
	chernobyl   = mv(45346, 2007, "The Battle of Chernobyl", "documentary")
	allHP       = []trakt.Movie{hp1, hp2, hp4, hp3, hp6, hp5, hp7, hp8}
	hp1Aliases  = []trakt.Alias{{Title: "Harry Potter and the Sorcerer's Stone", Country: "us"}, {Title: "HP1", Country: "us"}}
	searchIndex = map[string][]trakt.Movie{
		"the green mile": {greenMile, greenDoc},
		"alive":          {onlyLovers, aliveHash, alive93},
		"i am alive surviving the andes plane crash": {iAmAlive},
		"harry potter and the sorcerers stone":       {hp1},
		"sherlock holmes":                            {sh2009, sh2011, shYoung, sh2010},
		"sherlock holmes a game of shadows":          {sh2011, sh2009},
		"the battle of chernobyl":                    {chernobyl},
		"alive the miracles of the andes":            {alive93, aliveHash},
		"twins":                                      {mv(900001, 2000, "Twins"), mv(900002, 2000, "Twins")},
	}
)

type fakeTrakt struct {
	searches     []string
	aliasLookups []int
	failSearch   bool
}

func (f *fakeTrakt) SearchMovies(_ context.Context, q string, limit int) ([]trakt.SearchResult, error) {
	f.searches = append(f.searches, q)
	if f.failSearch {
		return nil, errors.New("trakt down")
	}
	key := strings.ToLower(strings.NewReplacer("'", "", ":", "").Replace(q))
	movies, ok := searchIndex[key]
	if !ok && strings.HasPrefix(key, "harry potter") {
		movies = allHP
	}
	var out []trakt.SearchResult
	for i, m := range movies {
		if i >= limit {
			break
		}
		out = append(out, trakt.SearchResult{Type: "movie", Movie: m})
	}
	return out, nil
}

func (f *fakeTrakt) MovieAliases(_ context.Context, id int) ([]trakt.Alias, error) {
	f.aliasLookups = append(f.aliasLookups, id)
	if id == 545 {
		return hp1Aliases, nil
	}
	return nil, nil
}

func in(line int, title string, year int, conf string, alts ...Guess) Input {
	return Input{LineNo: ip(line), Title: title, Year: ip(year), Confidence: conf, Alternatives: alts}
}

func TestNormalize(t *testing.T) {
	tests := []struct{ a, b string }{
		{"Harry Potter and the Philosopher's Stone", "harry potter and the philosophers stone"},
		{"Harry Potter and the Deathly Hallows: Part 1", "Harry Potter and the Deathly Hallows - Part One"},
		{"The Battle of Chernobyl", "Battle of Chernobyl"},
		{"Fast & Furious", "Fast and Furious"},
		{"Amélie", "Amelie"},
		{"Rocky II", "Rocky 2"},
		{"Sherlock Holmes: A Game of Shadows", "sherlock holmes  a game of shadows"},
		{"I Am Alive", "i am alive"},
		{"Spider-Man", "Spider Man"},
		{"#Alive", "Alive"},
	}
	for _, tt := range tests {
		if Normalize(tt.a) != Normalize(tt.b) {
			t.Errorf("Normalize(%q)=%q != Normalize(%q)=%q", tt.a, Normalize(tt.a), tt.b, Normalize(tt.b))
		}
	}
	different := []struct{ a, b string }{
		{"Alive", "I Am Alive"},
		{"Sherlock Holmes", "Young Sherlock Holmes"},
		{"Malcolm X", "Malcolm"},
		{"The", ""}, // a lone article is kept
	}
	for _, tt := range different {
		if Normalize(tt.a) == Normalize(tt.b) {
			t.Errorf("Normalize(%q) should differ from Normalize(%q)", tt.a, tt.b)
		}
	}
}

func TestYearDiffAndLoosely(t *testing.T) {
	if yearDiff(2007, ip(2006)) != 1 || yearDiff(2006, ip(2007)) != 1 || yearDiff(2000, nil) != -1 || yearDiff(0, ip(2000)) != -1 {
		t.Error("yearDiff wrong")
	}
	if !loosely("alive", "alive the miracle of the andes") || loosely("alive", "aliveness") || loosely("", "x") {
		t.Error("loosely wrong")
	}
}

// TestPage1 is the acceptance fixture from PLAN.md §12, using Gemini's
// actual output for page 1 (including the US-title variant for HP1).
func TestPage1(t *testing.T) {
	ins := []Input{
		in(1, "The Green Mile", 1999, "high"),
		in(2, "Alive", 1993, "high", Guess{Title: "Alive: The Miracle of the Andes", Year: ip(2006)}),
		{LineNo: ip(3), Title: "I Am Alive: Surviving the Andes Plane Crash", Year: ip(2010), Confidence: "medium", IsDocumentary: true},
		in(4, "Harry Potter and the Sorcerer's Stone", 2001, "high"),
		in(5, "Harry Potter and the Chamber of Secrets", 2002, "high"),
		in(6, "Harry Potter and the Prisoner of Azkaban", 2004, "high"),
		in(7, "Harry Potter and the Goblet of Fire", 2005, "high"),
		in(8, "Harry Potter and the Order of the Phoenix", 2007, "high"),
		in(9, "Harry Potter and the Half-Blood Prince", 2009, "high"),
		in(10, "Harry Potter and the Deathly Hallows: Part 1", 2010, "high"),
		in(11, "Harry Potter and the Deathly Hallows: Part 2", 2011, "high"),
		in(12, "Sherlock Holmes", 2009, "high"),
		in(13, "Sherlock Holmes: A Game of Shadows", 2011, "high"),
		{LineNo: ip(14), Title: "The Battle of Chernobyl", Year: ip(2006), Confidence: "high", IsDocumentary: true},
	}
	want := []struct {
		status string
		id     int
	}{
		{store.ItemMatched, 390},
		{store.ItemMatched, 3885},
		{store.ItemNeedsReview, 102461}, // medium confidence → review (PLAN: OK)
		{store.ItemAlreadyWatched, 545}, // via US alias; already in history
		{store.ItemMatched, 546},
		{store.ItemMatched, 547},
		{store.ItemMatched, 548},
		{store.ItemMatched, 549},
		{store.ItemMatched, 610},
		{store.ItemMatched, 7228},
		{store.ItemMatched, 7229},
		{store.ItemMatched, 5706}, // exact 2009 beats the 2010 film of the same name
		{store.ItemMatched, 41908},
		{store.ItemMatched, 45346}, // Trakt says 2007, Gemini 2006: ±1 is fine
	}
	ft := &fakeTrakt{}
	m := &Matcher{Trakt: ft}
	ds, err := m.MatchPage(context.Background(), ins, map[int]bool{545: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range ds {
		if d.Status != want[i].status || d.Chosen == nil || d.Chosen.TraktID != want[i].id {
			id := 0
			if d.Chosen != nil {
				id = d.Chosen.TraktID
			}
			t.Errorf("line %d: got %s/%d (%s), want %s/%d", i+1, d.Status, id, d.Note, want[i].status, want[i].id)
		}
		if len(d.Candidates) > maxCandidates {
			t.Errorf("line %d: %d candidates", i+1, len(d.Candidates))
		}
	}
	if !strings.Contains(ds[3].Note, "already") || !ds[3].Candidates[0].Watched {
		t.Errorf("HP1 note/watched flag: %+v", ds[3])
	}
	if !strings.Contains(ds[2].Note, "medium") {
		t.Errorf("review reason for line 3 = %q", ds[2].Note)
	}
	// Alias lookups only when no exact title match exists (HP1 only).
	if len(ft.aliasLookups) != 1 || ft.aliasLookups[0] != 545 {
		t.Errorf("alias lookups = %v", ft.aliasLookups)
	}
}

func TestDecisions(t *testing.T) {
	tests := []struct {
		name       string
		in         Input
		watched    map[int]bool
		wantStatus string
		wantID     int
		wantNote   string
	}{
		{"unreadable", Input{LineNo: ip(1), Confidence: "low"}, nil, store.ItemUnresolved, 0, "could not read"},
		{"no results", in(1, "Qwertyuiop Movie", 2000, "high"), nil, store.ItemUnresolved, 0, "no Trakt results"},
		{"low confidence goes to review", in(1, "The Green Mile", 1999, "low"), nil, store.ItemNeedsReview, 390, "low confidence"},
		{"wrong year goes to review", in(1, "The Green Mile", 1985, "high"), nil, store.ItemNeedsReview, 390, "year"},
		{"no year goes to review", Input{Title: "The Green Mile", Confidence: "high"}, nil, store.ItemNeedsReview, 390, ""},
		{"exact year picks between same-title films", in(1, "Sherlock Holmes", 2010, "high"), nil, store.ItemMatched, 21507, ""},
		{"single ±1 year is enough", in(1, "Sherlock Holmes", 2008, "high"), nil, store.ItemMatched, 5706, ""},
		{"two films, same title and year → review", in(1, "Twins", 2000, "high"), nil, store.ItemNeedsReview, 0, "2 movies share"},
		{"title mismatch → review with best guess", in(1, "Alive: The Miracles of the Andes", 1993, "high"), nil, store.ItemNeedsReview, 3885, "no Trakt title matches"},
		{"watched but needs review stays in review", in(1, "The Green Mile", 1999, "medium"), map[int]bool{390: true}, store.ItemNeedsReview, 390, ""},
		{"watched and matched → already watched", in(1, "The Green Mile", 1999, "high"), map[int]bool{390: true}, store.ItemAlreadyWatched, 390, "already"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Matcher{Trakt: &fakeTrakt{}}
			d, err := m.Match(context.Background(), tt.in, tt.watched)
			if err != nil {
				t.Fatal(err)
			}
			if d.Status != tt.wantStatus {
				t.Fatalf("status = %s (%s), want %s", d.Status, d.Note, tt.wantStatus)
			}
			if tt.wantID != 0 && (d.Chosen == nil || d.Chosen.TraktID != tt.wantID) {
				t.Errorf("chosen = %+v, want %d", d.Chosen, tt.wantID)
			}
			if tt.wantNote != "" && !strings.Contains(d.Note, tt.wantNote) {
				t.Errorf("note = %q, want it to contain %q", d.Note, tt.wantNote)
			}
		})
	}
}

func TestAlternativeTitleIsSearchedAndScored(t *testing.T) {
	ft := &fakeTrakt{}
	m := &Matcher{Trakt: ft}
	// Primary reading is wrong; the alternative is right.
	d, err := m.Match(context.Background(),
		in(1, "The Green Smile", 1999, "medium", Guess{Title: "The Green Mile", Year: ip(1999)}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != store.ItemNeedsReview || d.Chosen.TraktID != 390 || !strings.Contains(d.Note, "alternative") {
		t.Fatalf("got %s %+v %q", d.Status, d.Chosen, d.Note)
	}
	if len(ft.searches) != 2 {
		t.Errorf("searches = %v", ft.searches)
	}
}

func TestDuplicatesOnPageAndAcrossPages(t *testing.T) {
	m := &Matcher{Trakt: &fakeTrakt{}}
	ins := []Input{
		in(1, "The Green Mile", 1999, "high"),
		in(2, "The Green Mile", 1999, "high"),
		in(3, "Harry Potter and the Chamber of Secrets", 2002, "high"),
	}
	ds, err := m.MatchPage(context.Background(), ins, nil, map[int]string{546: "p1 #5"})
	if err != nil {
		t.Fatal(err)
	}
	if ds[0].Status != store.ItemMatched {
		t.Errorf("first occurrence = %s", ds[0].Status)
	}
	if ds[1].Status != store.ItemAlreadyWatched || !strings.Contains(ds[1].Note, "duplicate in notebook (#1)") {
		t.Errorf("same-page duplicate = %s %q", ds[1].Status, ds[1].Note)
	}
	if ds[2].Status != store.ItemAlreadyWatched || !strings.Contains(ds[2].Note, "p1 #5") {
		t.Errorf("cross-page duplicate = %s %q", ds[2].Status, ds[2].Note)
	}
}

func TestSearchErrorPropagates(t *testing.T) {
	m := &Matcher{Trakt: &fakeTrakt{failSearch: true}}
	if _, err := m.MatchPage(context.Background(), []Input{in(7, "X", 2000, "high")}, nil, nil); err == nil || !strings.Contains(err.Error(), "#7") {
		t.Fatalf("err = %v", err)
	}
}

func TestFromGemini(t *testing.T) {
	title := "Alive"
	got := FromGemini(gemini.Item{LineNo: ip(2), Title: &title, Year: ip(1993), Confidence: "high",
		Alternatives: []gemini.Alternative{{Title: "Alive 2", Year: nil}}})
	if got.Title != "Alive" || *got.LineNo != 2 || len(got.Alternatives) != 1 || got.Alternatives[0].Year != nil {
		t.Fatalf("got %+v", got)
	}
	if FromGemini(gemini.Item{}).Title != "" {
		t.Fatal("nil title should become empty")
	}
}
