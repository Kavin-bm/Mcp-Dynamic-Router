package router

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

// A word may contain '.' and '-' (main.go, v1.2, text-to-speech) but not end in
// one, so "calendar." at the end of a sentence is the same word as "calendar".
// \p{M} are the vowel signs and accents that Hindi, Tamil and many other
// scripts write as separate characters; without them every word falls apart.
var tokenPattern = regexp.MustCompile(`[\p{L}\p{N}](?:[\p{L}\p{M}\p{N}_+.-]*[\p{L}\p{M}\p{N}_+])?`)

// Invisible joiners only change how letters are drawn, and not every keyboard
// writes them.
var joiners = strings.NewReplacer("\u200c", "", "\u200d", "")

// Standard general English stop words plus router boilerplate ("please",
// "tool", "use", "want") and apostrophe contraction suffixes ("d", "ll", "m",
// "re", "s", "t", "ve"). Action and directional words like "show", "turn",
// "off", "get", "list" are intentionally excluded.
var stopWords = map[string]struct{}{
	"a": {}, "about": {}, "above": {}, "after": {}, "again": {}, "against": {},
	"all": {}, "already": {}, "also": {}, "although": {}, "am": {}, "an": {}, "and": {}, "any": {}, "anyway": {}, "are": {}, "as": {}, "at": {},
	"be": {}, "because": {}, "been": {}, "before": {}, "being": {}, "below": {}, "between": {}, "both": {}, "but": {}, "by": {},
	"can": {}, "could": {}, "d": {}, "did": {}, "do": {}, "does": {}, "doing": {}, "during": {},
	"each": {}, "else": {}, "even": {}, "ever": {}, "every": {}, "few": {}, "for": {}, "from": {}, "further": {},
	"had": {}, "has": {}, "have": {}, "having": {}, "he": {}, "her": {}, "here": {}, "hers": {}, "herself": {}, "him": {}, "himself": {}, "his": {}, "how": {}, "however": {},
	"i": {}, "if": {}, "in": {}, "into": {}, "is": {}, "it": {}, "its": {}, "itself": {},
	"just": {}, "ll": {}, "m": {}, "many": {}, "me": {}, "more": {}, "most": {}, "much": {}, "my": {}, "myself": {},
	"next": {}, "no": {}, "nor": {}, "not": {}, "now": {}, "of": {}, "on": {}, "once": {}, "only": {}, "or": {}, "other": {}, "our": {}, "ours": {}, "ourselves": {}, "out": {}, "over": {}, "own": {},
	"please": {}, "re": {}, "really": {}, "s": {}, "same": {}, "she": {}, "should": {}, "so": {}, "some": {}, "still": {}, "such": {},
	"t": {}, "than": {}, "that": {}, "the": {}, "their": {}, "theirs": {}, "them": {}, "themselves": {}, "then": {}, "there": {}, "these": {}, "they": {}, "this": {}, "those": {}, "though": {}, "through": {}, "to": {}, "too": {}, "tool": {},
	"under": {}, "until": {}, "use": {}, "ve": {}, "very": {},
	"want": {}, "was": {}, "we": {}, "were": {}, "what": {}, "whatever": {}, "when": {}, "where": {}, "whether": {}, "which": {}, "while": {}, "who": {}, "whom": {}, "why": {}, "will": {}, "with": {}, "would": {},
	"yet": {}, "you": {}, "your": {}, "yours": {}, "yourself": {}, "yourselves": {},
}

func tokenize(text string) []string {
	words := tokenPattern.FindAllString(joiners.Replace(strings.ToLower(text)), -1)
	result := words[:0]
	for _, word := range words {
		if _, ignored := stopWords[word]; !ignored {
			stemmed := stem(word)
			if stemmed != "" {
				result = append(result, stemmed)
			}
		}
	}
	return result
}

// stem implements a lightweight English suffix-stripping stemmer.
// It normalizes common verb and noun inflections (e.g. -ing, -ed, -ies, -s,
// and trailing silent -e) to shared base forms with zero external dependencies.
func stem(word string) string {
	if len(word) <= 3 {
		return word
	}
	switch {
	case strings.HasSuffix(word, "sses"):
		word = word[:len(word)-2]
	case strings.HasSuffix(word, "ies") && len(word) > 4:
		word = word[:len(word)-3] + "y"
	case strings.HasSuffix(word, "ing") && len(word) > 5:
		word = collapseDoubled(word[:len(word)-3])
	case strings.HasSuffix(word, "ed") && len(word) > 4:
		word = collapseDoubled(word[:len(word)-2])
	case (strings.HasSuffix(word, "ches") || strings.HasSuffix(word, "shes") || strings.HasSuffix(word, "xes") || strings.HasSuffix(word, "zes")) && len(word) > 4:
		word = word[:len(word)-2]
	case strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss"):
		word = word[:len(word)-1]
	}
	if len(word) > 3 && strings.HasSuffix(word, "e") && !strings.HasSuffix(word, "ee") {
		word = word[:len(word)-1]
	}
	return word
}

func collapseDoubled(word string) string {
	n := len(word)
	if n >= 3 && word[n-1] == word[n-2] && word[n-1] != 'l' && word[n-1] != 's' && word[n-1] != 'z' {
		return word[:n-1]
	}
	return word
}

type posting struct {
	docIndex int
	tf       int
}

type lexicalIndex struct {
	documents     [][]string
	docLengths    []int
	invertedIndex map[string][]posting
	idf           map[string]float64
	singleDocIDF  float64
	avgLength     float64
}

func newLexicalIndex(texts []string) *lexicalIndex {
	index := &lexicalIndex{
		documents:     make([][]string, 0, len(texts)),
		docLengths:    make([]int, len(texts)),
		invertedIndex: make(map[string][]posting),
		idf:           make(map[string]float64),
	}
	documentFrequency := make(map[string]int)
	for docIndex, text := range texts {
		tokens := tokenize(text)
		index.documents = append(index.documents, tokens)
		index.docLengths[docIndex] = len(tokens)
		index.avgLength += float64(len(tokens))
		tfMap := make(map[string]int)
		for _, token := range tokens {
			tfMap[token]++
		}
		for token, count := range tfMap {
			documentFrequency[token]++
			index.invertedIndex[token] = append(index.invertedIndex[token], posting{
				docIndex: docIndex,
				tf:       count,
			})
		}
	}
	if len(texts) > 0 {
		index.avgLength /= float64(len(texts))
		index.singleDocIDF = math.Log(1 + (float64(len(texts))-0.5)/1.5)
	}
	for token, frequency := range documentFrequency {
		index.idf[token] = math.Log(1 + (float64(len(texts)-frequency)+0.5)/(float64(frequency)+0.5))
	}
	return index
}

// scores returns absolute query-coverage BM25 scores in [0, 1] rather than
// dividing by the top-scoring document. Out-of-vocabulary query tokens contribute
// to the denominator so weak partial matches on unrelated queries stay low.
func (i *lexicalIndex) scores(query string) []float64 {
	scores := make([]float64, len(i.docLengths))
	if len(i.docLengths) == 0 || i.avgLength == 0 {
		return scores
	}
	queryTokens := tokenize(query)
	if len(queryTokens) == 0 {
		return scores
	}

	const (
		k1       = 1.2
		b        = 0.4
		oovScale = 0.85
		refScale = 1.35
	)

	unique := make([]string, 0, len(queryTokens))
	seen := make(map[string]struct{}, len(queryTokens))
	queryNorm := 0.0
	oovWeight := oovScale * i.singleDocIDF
	for _, token := range queryTokens {
		if _, dup := seen[token]; dup {
			continue
		}
		seen[token] = struct{}{}
		unique = append(unique, token)
		if idf, exists := i.idf[token]; exists && idf > 0 {
			queryNorm += idf
		} else if !isAllDigits(token) {
			queryNorm += oovWeight
		}
	}
	if queryNorm == 0 {
		queryNorm = oovWeight * float64(len(unique))
	}
	queryNorm *= refScale
	if queryNorm <= 0 {
		return scores
	}

	for _, token := range unique {
		idf, exists := i.idf[token]
		if !exists || idf <= 0 {
			continue
		}
		postings := i.invertedIndex[token]
		for _, p := range postings {
			count := float64(p.tf)
			docLen := float64(i.docLengths[p.docIndex])
			denominator := count + k1*(1-b+b*docLen/i.avgLength)
			scores[p.docIndex] += idf * count * (k1 + 1) / denominator
		}
	}
	for idx, score := range scores {
		if score > 0 {
			scores[idx] = math.Min(1.0, score/queryNorm)
		}
	}
	return scores
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func rankedIndices(scores []float64) []int {
	indices := make([]int, len(scores))
	for index := range indices {
		indices[index] = index
	}
	sort.SliceStable(indices, func(i, j int) bool {
		if scores[indices[i]] == scores[indices[j]] {
			return indices[i] < indices[j]
		}
		return scores[indices[i]] > scores[indices[j]]
	})
	return indices
}
