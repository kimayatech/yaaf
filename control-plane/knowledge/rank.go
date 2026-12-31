package knowledge

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode"
)

const maxTerms = 40

// terms are the different words of a query that say something.
func terms(query string) (out []string) {
	for _, w := range tokens(query) {
		if !stop[w] && !slices.Contains(out, w) {
			if out = append(out, w); len(out) == maxTerms {
				break
			}
		}
	}
	return out
}

func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
}

var stop = func() map[string]bool {
	out := map[string]bool{}
	for w := range strings.FieldsSeq(`a about after all also am an and any are as at be because been before but by can could did do does for from get had has have
		how i if in into is it its just like may me more my no not of on or our please s should so some t than that the their them then there these they this
		those to up us was we were what when where which who why will with would you your`) {
		out[w] = true
	}
	return out
}()

// stem lets refund, refunds and refunded be the same word. It only has to be the same on
// both sides.
func stem(w string) string {
	if len(w) < 5 {
		return strings.TrimSuffix(w, "s")
	}
	for _, end := range [][2]string{{"ies", "y"}, {"ing", ""}, {"ed", ""}, {"es", ""}, {"s", ""}} {
		if base, ok := strings.CutSuffix(w, end[0]); ok && len(base) >= 3 {
			w = base + end[1]
			break
		}
	}
	return strings.TrimSuffix(w, "e")
}

// byWords sorts hits by how well their words fit the query (BM25), and drops those that have
// none of them if strict is set.
func byWords(query string, hits []Hit, strict bool) []Hit {
	var want []string
	for _, t := range terms(query) {
		if t = stem(t); !slices.Contains(want, t) {
			want = append(want, t)
		}
	}
	type scored struct {
		hit    Hit
		counts []float64
		length float64
		score  float64
	}
	all := make([]scored, len(hits))
	having := make([]float64, len(want))
	total := 0.0
	for i, h := range hits {
		s := scored{hit: h, counts: make([]float64, len(want))}
		count := func(text string, weight float64) {
			for _, w := range tokens(text) {
				s.length++
				if at := slices.Index(want, stem(w)); at >= 0 {
					s.counts[at] += weight
				}
			}
		}
		count(h.Text, 1)
		count(h.Heading, 2)
		for t, n := range s.counts {
			if n > 0 {
				having[t]++
			}
		}
		total += s.length
		all[i] = s
	}
	mean := total / float64(max(len(all), 1))
	for i := range all {
		s := &all[i]
		for t, n := range s.counts {
			rare := math.Log(1 + (float64(len(all))-having[t]+0.5)/(having[t]+0.5))
			s.score += rare * n * 2.2 / (n + 1.2*(0.25+0.75*s.length/mean))
		}
	}
	slices.SortStableFunc(all, func(a, b scored) int { return cmp.Compare(b.score, a.score) })
	out := make([]Hit, 0, len(all))
	for _, s := range all {
		if s.score > 0 || !strict {
			out = append(out, s.hit)
		}
	}
	return out
}

// merge joins rankings: what is near the top of any comes first, what is so in all of them
// even more so.
func merge(limit int, rankings ...[]Hit) []Hit {
	type key struct {
		doc string
		n   int
	}
	scores, hits := map[key]float64{}, map[key]Hit{}
	var order []key
	for _, ranking := range rankings {
		for at, h := range ranking {
			k := key{h.DocumentID, h.n}
			if _, ok := hits[k]; !ok {
				hits[k] = h
				order = append(order, k)
			}
			scores[k] += 1 / float64(60+at)
		}
	}
	slices.SortStableFunc(order, func(a, b key) int { return cmp.Compare(scores[b], scores[a]) })
	out := make([]Hit, 0, limit)
	for _, k := range order[:min(limit, len(order))] {
		out = append(out, hits[k])
	}
	return out
}
