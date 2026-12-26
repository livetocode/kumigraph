package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	uni "unicode"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2/analysis"
	"github.com/blevesearch/bleve/v2/analysis/lang/en"
	"github.com/blevesearch/bleve/v2/analysis/lang/fr"
	"github.com/blevesearch/bleve/v2/analysis/token/lowercase"
	"github.com/blevesearch/bleve/v2/analysis/token/porter"
	"github.com/blevesearch/bleve/v2/analysis/token/unicodenorm"
	"github.com/blevesearch/bleve/v2/analysis/tokenizer/unicode"
	"github.com/blevesearch/bleve/v2/registry"
	"golang.org/x/text/unicode/norm"

	"github.com/livetocode/kumigraph/model"
)

// The words of the indexes term and fulltext are cut by the library that Dgraph uses, with the same steps
// (tok/bleve.go and tok/tok.go in Dgraph): the text search of PostgreSQL cuts and stems differently. They
// are stored next to the text, in an array of their own. Without a language Dgraph takes English.
//
// Other forms of each word are stored with it, so that a search finds what a person expects, and at least what Dgraph finds:
//   - without its accents: securite finds Sécurité;
//   - its parts, when it holds a punctuation: inscription finds d'inscription, azurecr finds acr.azurecr.io;
//   - for fulltext, its French stem as well as the English one: a text does not say its language.
var (
	splitter   = unicode.NewUnicodeTokenizer()
	lower      = lowercase.NewLowerCaseFilter()
	normalizer = must(unicodenorm.NewUnicodeNormalizeFilter(unicodenorm.NFKC))
	cache      = registry.NewCache()
	stopWords  = must(cache.TokenFilterNamed(en.StopName))
	stemmer    = must(cache.TokenFilterNamed(porter.Name))
	frenchStop = must(cache.TokenMapNamed(fr.StopName))
	french     = must(cache.TokenFilterNamed(fr.LightStemmerName))
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// textIndexes are the indexes of f that need the words of the text.
func textIndexes(f *model.Field) []string {
	if f.Kind != model.Scalar || f.Scalar != "String" {
		return nil
	}
	var out []string
	for _, kind := range []string{"term", "fulltext", "ngram"} {
		if f.HasSearch(kind) {
			out = append(out, kind)
		}
	}
	return out
}

// textColumn is the column of the words of f.
func textColumn(f *model.Field, kind string) string { return short(f.Name + "." + kind) }

func tokenize(text string) analysis.TokenStream {
	if text == "" {
		return nil
	}
	return normalizer.Filter(lower.Filter(splitter.Tokenize([]byte(text))))
}

// words cuts the texts and returns each word once, with its other forms.
func words(kind string, texts ...string) []string {
	out, seen := []string{}, map[string]bool{}
	add := func(w string) {
		if w = shorten(w); w != "" && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	for _, text := range texts {
		tokens := tokenize(text)
		if kind == "ngram" { // the words, and the groups of 2 to 4 words that follow each other
			tokens = stemmer.Filter(stopWords.Filter(tokens))
			for i := range tokens {
				for n := 1; n <= 4 && i+n <= len(tokens); n++ {
					add(group(tokens[i : i+n]))
				}
			}
			continue
		}
		if kind == "fulltext" {
			tokens = stopWords.Filter(tokens)
		}
		for _, t := range tokens {
			w := string(t.Term) // the filters below change the token
			for _, form := range forms(kind, w) {
				add(form)
			}
			for _, part := range parts(w) {
				for _, form := range forms(kind, part) {
					add(form)
				}
			}
		}
	}
	return out
}

// forms returns what a word is looked for by: first as Dgraph has it, then without accents and with the French stem.
func forms(kind, w string) []string {
	plain := fold(w)
	if kind == "term" {
		if plain == w {
			return []string{w}
		}
		return []string{w, plain}
	}
	out := []string{stem(stemmer, w)}
	for _, f := range []string{stem(stemmer, plain), stem(french, plain)} {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func stem(f analysis.TokenFilter, w string) string {
	return string(f.Filter(analysis.TokenStream{{Term: []byte(w)}})[0].Term)
}

// parts returns the pieces of a word with a punctuation inside, that the splitter keeps whole, such as d'inscription,
// azurecr.io or fire_safety. A single letter is not a piece worth having.
func parts(w string) []string {
	l := strings.FieldsFunc(w, func(r rune) bool { return !letter(r) })
	if len(l) == 1 && l[0] == w {
		return nil
	}
	return slices.DeleteFunc(l, func(p string) bool { return utf8.RuneCountInString(p) < 2 })
}

func letter(r rune) bool { return uni.IsLetter(r) || uni.IsDigit(r) || uni.Is(uni.Mn, r) }

// fold takes the accents away.
func fold(w string) string {
	for i := 0; ; i++ {
		if i == len(w) {
			return w
		}
		if w[i] >= utf8.RuneSelf {
			break
		}
	}
	var b strings.Builder
	for _, r := range norm.NFD.String(w) {
		switch {
		case r == 'œ':
			b.WriteString("oe")
		case r == 'æ':
			b.WriteString("ae")
		case !uni.Is(uni.Mn, r):
			b.WriteRune(r)
		}
	}
	return norm.NFC.String(b.String())
}

func group(tokens analysis.TokenStream) string {
	terms := make([]string, len(tokens))
	for i, t := range tokens {
		terms[i] = string(t.Term)
	}
	return shorten(strings.Join(terms, " "))
}

// shorten replaces the end of a very long word, such as an encoded file, by a hash: PostgreSQL refuses a key of
// more than about 2700 bytes in an index. The words of the filters go through it too, so the answers stay the same.
func shorten(w string) string {
	if len(w) <= 1000 {
		return w
	}
	h := sha256.Sum256([]byte(w))
	return strings.ToValidUTF8(w[:200], "") + hex.EncodeToString(h[:])
}

// queryWords cuts the text of a filter. Each word comes with the forms it may be found by: any of them will do. ngram
// has groups of 3 words, or a single group when the text is shorter.
func queryWords(kind, text string) [][]string {
	var out [][]string
	tokens := tokenize(text)
	if kind == "ngram" {
		tokens = stemmer.Filter(stopWords.Filter(tokens))
		n := min(3, len(tokens))
		for i := 0; n > 0 && i+n <= len(tokens); i++ {
			out = append(out, []string{group(tokens[i : i+n])})
		}
		return out
	}
	var small [][]string
	if kind == "fulltext" {
		tokens = stopWords.Filter(tokens)
	}
	for _, t := range tokens {
		w := string(t.Term)
		all := forms(kind, w)
		if p := parts(w); strings.ContainsAny(w, "'’") && len(p) > 0 { // l'inscription is looked for as inscription too
			longest := slices.MaxFunc(p, func(a, b string) int { return len(a) - len(b) })
			all = append(all, forms(kind, longest)...)
		}
		for i := range all {
			all[i] = shorten(all[i])
		}
		if kind == "fulltext" && frenchStop[w] {
			small = append(small, all)
		} else {
			out = append(out, all)
		}
	}
	if len(out) == 0 { // nothing but small French words, that may be English ones
		return small
	}
	return out
}

// wordsOf does it for a value of f as the driver gets it.
func wordsOf(kind string, v any) any {
	switch v := v.(type) {
	case nil:
		return nil
	case string:
		return words(kind, v)
	case []string:
		return words(kind, v...)
	}
	panic(fmt.Sprintf("words of a %T", v))
}

// textFilters gives the index of each filter, and whether all the words are needed.
var textFilters = map[string]struct {
	index string
	all   bool
}{
	"anyofterms": {"term", false}, "allofterms": {"term", true},
	"anyoftext": {"fulltext", false}, "alloftext": {"fulltext", true},
	"ngram": {"ngram", false},
}
