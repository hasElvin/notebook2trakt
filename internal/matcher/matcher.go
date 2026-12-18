// Package matcher turns an extracted notebook line into a Trakt match
// decision: matched, needs_review, unresolved or already_watched.
package matcher

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/hasElvin/notebook2trakt/internal/gemini"
	"github.com/hasElvin/notebook2trakt/internal/store"
	"github.com/hasElvin/notebook2trakt/internal/trakt"
)

const (
	primaryLimit   = 20 // Trakt ignores year filters, so fetch enough to find the right year
	altLimit       = 10
	maxCandidates  = 5
	maxAliasChecks = 3
)

// Searcher is the part of the Trakt client the matcher needs.
type Searcher interface {
	SearchMovies(ctx context.Context, query string, limit int) ([]trakt.SearchResult, error)
	MovieAliases(ctx context.Context, traktID int) ([]trakt.Alias, error)
}

// Guess is a title/year the model proposed.
type Guess struct {
	Title string
	Year  *int
}

// Input is one extracted line.
type Input struct {
	LineNo        *int
	Title         string // "" when unreadable
	Year          *int
	Confidence    string
	IsDocumentary bool
	Alternatives  []Guess
}

// FromGemini converts an extracted item.
func FromGemini(it gemini.Item) Input {
	in := Input{LineNo: it.LineNo, Year: it.Year, Confidence: it.Confidence, IsDocumentary: it.IsDocumentary}
	if it.Title != nil {
		in.Title = *it.Title
	}
	for _, a := range it.Alternatives {
		in.Alternatives = append(in.Alternatives, Guess{Title: a.Title, Year: a.Year})
	}
	return in
}

// Decision is the outcome for one line.
type Decision struct {
	Status     string           // store.Item* status
	Chosen     *store.Candidate // matched movie, or the preselected one for review
	Candidates []store.Candidate
	Note       string
}

// Matcher matches lines against Trakt.
type Matcher struct {
	Trakt Searcher
}

// candidate is a Trakt movie plus scoring details.
type candidate struct {
	movie      trakt.Movie
	rank       int  // position in search results (lower = more relevant)
	titleMatch bool // normalized title equals the primary guess (or one of its aliases)
	altMatch   bool // normalized title equals an alternative guess
	yearDiff   int  // |candidate year - guessed year|; -1 when unknown
	score      int
	viaAlias   string
}

// Match decides one line. watched holds the user's watched Trakt IDs.
func (m *Matcher) Match(ctx context.Context, in Input, watched map[int]bool) (Decision, error) {
	if strings.TrimSpace(in.Title) == "" {
		return Decision{Status: store.ItemUnresolved, Note: "could not read this line"}, nil
	}

	cands, err := m.search(ctx, in)
	if err != nil {
		return Decision{}, err
	}
	if len(cands) == 0 {
		return Decision{Status: store.ItemUnresolved, Note: "no Trakt results"}, nil
	}
	if err := m.checkAliases(ctx, in, cands); err != nil {
		return Decision{}, err
	}
	for _, c := range cands {
		c.score = score(in, c)
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].score > cands[j].score })

	pick := pickConfident(cands)
	d := Decision{}
	switch {
	case pick != nil && in.Confidence == gemini.ConfidenceHigh:
		d.Status = store.ItemMatched
		if pick.viaAlias != "" {
			d.Note = fmt.Sprintf("matched via alternative title %q", pick.viaAlias)
		}
	default:
		d.Status = store.ItemNeedsReview
		if pick == nil {
			pick = cands[0]
		}
		d.Note = reviewReason(in, cands, pick)
	}

	// Keep the pick first, then the best others, up to maxCandidates.
	ordered := []*candidate{pick}
	for _, c := range cands {
		if c != pick && len(ordered) < maxCandidates {
			ordered = append(ordered, c)
		}
	}
	for _, c := range ordered {
		d.Candidates = append(d.Candidates, toStore(c, watched))
	}
	d.Chosen = &d.Candidates[0]

	if d.Status == store.ItemMatched && watched[d.Chosen.TraktID] {
		d.Status = store.ItemAlreadyWatched
		d.Note = "already in your Trakt history"
	}
	return d, nil
}

// MatchPage matches every line of a page and marks duplicates: a movie that
// appears earlier on this page or is already chosen on another page
// (claimed: trakt ID → "p1 #4") is kept only once.
func (m *Matcher) MatchPage(ctx context.Context, ins []Input, watched map[int]bool, claimed map[int]string) ([]Decision, error) {
	out := make([]Decision, len(ins))
	seen := map[int]string{}
	for i, in := range ins {
		d, err := m.Match(ctx, in, watched)
		if err != nil {
			return nil, fmt.Errorf("line %s: %w", lineLabel(in.LineNo), err)
		}
		if d.Status == store.ItemMatched {
			id := d.Chosen.TraktID
			where, dup := seen[id]
			if !dup {
				where, dup = claimed[id]
			}
			if dup {
				d.Status = store.ItemAlreadyWatched
				d.Note = "duplicate in notebook (" + where + ")"
			} else {
				seen[id] = lineLabel(in.LineNo)
			}
		}
		out[i] = d
	}
	return out, nil
}

func lineLabel(n *int) string {
	if n == nil {
		return "line ?"
	}
	return fmt.Sprintf("#%d", *n)
}

// search queries Trakt with the title and each alternative, de-duplicating.
func (m *Matcher) search(ctx context.Context, in Input) ([]*candidate, error) {
	byID := map[int]*candidate{}
	var list []*candidate
	queries := []Guess{{Title: in.Title, Year: in.Year}}
	queried := map[string]bool{Normalize(in.Title): true}
	for _, a := range in.Alternatives {
		if n := Normalize(a.Title); n != "" && !queried[n] {
			queried[n] = true
			queries = append(queries, a)
		}
	}
	for qi, q := range queries {
		limit := altLimit
		if qi == 0 {
			limit = primaryLimit
		}
		res, err := m.Trakt.SearchMovies(ctx, q.Title, limit)
		if err != nil {
			return nil, err
		}
		for i, r := range res {
			if r.Movie.IDs.Trakt == 0 {
				continue
			}
			rank := i + qi*primaryLimit // results of the main title rank first
			if c, ok := byID[r.Movie.IDs.Trakt]; ok {
				if rank < c.rank {
					c.rank = rank
				}
				continue
			}
			c := &candidate{movie: r.Movie, rank: rank}
			byID[r.Movie.IDs.Trakt] = c
			list = append(list, c)
		}
	}

	primary := Normalize(in.Title)
	for _, c := range list {
		nt := Normalize(c.movie.Title)
		c.titleMatch = nt == primary
		for _, a := range in.Alternatives {
			if nt == Normalize(a.Title) {
				c.altMatch = true
			}
		}
		c.yearDiff = yearDiff(c.movie.Year, in.Year)
	}
	return list, nil
}

// checkAliases handles regional titles (e.g. US "Sorcerer's Stone" vs
// Trakt's "Philosopher's Stone"): if nothing matches the title exactly, look
// at the alternative titles of the most relevant candidates with a fitting year.
func (m *Matcher) checkAliases(ctx context.Context, in Input, cands []*candidate) error {
	for _, c := range cands {
		if c.titleMatch {
			return nil
		}
	}
	primary := Normalize(in.Title)
	byRank := append([]*candidate(nil), cands...)
	sort.SliceStable(byRank, func(i, j int) bool { return byRank[i].rank < byRank[j].rank })
	checks := 0
	for _, c := range byRank {
		if checks >= maxAliasChecks {
			break
		}
		if c.yearDiff < 0 || c.yearDiff > 1 {
			continue
		}
		checks++
		aliases, err := m.Trakt.MovieAliases(ctx, c.movie.IDs.Trakt)
		if err != nil {
			return err
		}
		for _, a := range aliases {
			if Normalize(a.Title) == primary {
				c.titleMatch = true
				c.viaAlias = in.Title
				break
			}
		}
	}
	return nil
}

// pickConfident returns the single candidate that clearly matches: title
// equal (directly or via alias) and year within ±1, preferring a unique
// exact year. nil if there is no clear winner.
func pickConfident(cands []*candidate) *candidate {
	var exact, near []*candidate
	for _, c := range cands {
		if !c.titleMatch {
			continue
		}
		switch c.yearDiff {
		case 0:
			exact = append(exact, c)
		case 1:
			near = append(near, c)
		}
	}
	if len(exact) == 1 {
		return exact[0]
	}
	if len(exact) == 0 && len(near) == 1 {
		return near[0]
	}
	return nil
}

// score ranks candidates for display; the decision itself uses pickConfident.
func score(in Input, c *candidate) int {
	s := 0
	switch {
	case c.titleMatch:
		s += 100
	case c.altMatch:
		s += 80
	case loosely(Normalize(c.movie.Title), Normalize(in.Title)):
		s += 30
	}
	switch c.yearDiff {
	case -1: // unknown
	case 0:
		s += 30
	case 1:
		s += 15
	default:
		s -= 20
	}
	if bonus := 20 - c.rank; bonus > 0 {
		s += bonus
	}
	if in.IsDocumentary == isDocumentary(c.movie) {
		s += 5
	}
	return s
}

func reviewReason(in Input, cands []*candidate, pick *candidate) string {
	switch {
	case pick.titleMatch && in.Confidence != gemini.ConfidenceHigh:
		return "the handwriting reading was not certain (" + in.Confidence + " confidence)"
	case !pick.titleMatch && pick.altMatch:
		return "matches one of the alternative readings, not the main one"
	case !pick.titleMatch:
		return "no Trakt title matches exactly"
	}
	n := 0
	for _, c := range cands {
		if c.titleMatch && c.yearDiff >= 0 && c.yearDiff <= 1 {
			n++
		}
	}
	if n > 1 {
		return fmt.Sprintf("%d movies share this title and year", n)
	}
	return "year does not match"
}

func toStore(c *candidate, watched map[int]bool) store.Candidate {
	return store.Candidate{
		TraktID: c.movie.IDs.Trakt,
		Title:   c.movie.Title,
		Year:    c.movie.Year,
		Slug:    c.movie.IDs.Slug,
		Score:   c.score,
		Watched: watched[c.movie.IDs.Trakt],
	}
}

func isDocumentary(m trakt.Movie) bool {
	for _, g := range m.Genres {
		if g == "documentary" {
			return true
		}
	}
	return false
}

func yearDiff(candYear int, guess *int) int {
	if guess == nil || *guess == 0 || candYear == 0 {
		return -1
	}
	d := candYear - *guess
	if d < 0 {
		d = -d
	}
	return d
}

// loosely reports whether one normalized title starts with the other at a
// word boundary ("alive" vs "alive the miracle of the andes").
func loosely(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return strings.HasPrefix(b, a+" ")
}

var numberWords = map[string]string{
	"one": "1", "two": "2", "three": "3", "four": "4", "five": "5",
	"six": "6", "seven": "7", "eight": "8", "nine": "9", "ten": "10",
	// Roman numerals, except "i", "v" and "x", which are usually words/letters.
	"ii": "2", "iii": "3", "iv": "4", "vi": "6", "vii": "7", "viii": "8", "ix": "9",
}

var foldMap = map[rune]string{
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'æ': "ae", 'ç': "c",
	'è': "e", 'é': "e", 'ê': "e", 'ë': "e", 'ì': "i", 'í': "i", 'î': "i", 'ï': "i",
	'ñ': "n", 'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ø': "o", 'œ': "oe",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ý': "y", 'ÿ': "y", 'ß': "ss",
}

// Normalize makes titles comparable: lowercase, accents folded, "&" → "and",
// apostrophes dropped, other punctuation (":" "-" "." …) treated as spaces,
// number words/roman numerals as digits, and a leading article removed.
func Normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r == '\'' || r == '’' || r == '‘' || r == '`':
			// "Philosopher's" == "Philosophers"
		case r == '&':
			b.WriteString(" and ")
		case foldMap[r] != "":
			b.WriteString(foldMap[r])
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	words := strings.Fields(b.String())
	for i, w := range words {
		if n, ok := numberWords[w]; ok {
			words[i] = n
		}
	}
	if len(words) > 1 {
		switch words[0] {
		case "the", "a", "an":
			words = words[1:]
		}
	}
	return strings.Join(words, " ")
}
