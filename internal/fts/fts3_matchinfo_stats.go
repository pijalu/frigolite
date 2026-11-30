package fts

import "strings"

// MatchInfoX computes the 'x' format values for one phrase of a MATCH query:
// for each column, [local hits in the current row, global occurrences,
// global rows] (fts3_snippet.c fts3ExprLocalHitsCb / fts3ExprGlobalHitsCb).
// The current row is identified by docID. The phrase's scope (itself or its
// enclosing NEAR) bounds the global statistics.
func (t *FTS3Table) MatchInfoX(phrase, scope QueryNode, side int, gate QueryNode, docID int64) []uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	nCol := len(t.columnNames)
	out := make([]uint32, nCol*3)
	// Local hits come from the phrase's own position list for the current row
	// (sqlite3Fts3EvalPhrasePoslist). Phrases inside an unmatched AND/NEAR gate
	// contribute zero local hits. NEAR participation is applied by
	// phraseCountsFor through scope.
	local := localMatchInfoCounts(t.index, docID, phrase, scope, side, nCol, gate)
	globalOcc, globalRows := t.globalPhraseStats(phrase, scope, side, nCol, docID, gate)
	for i := 0; i < nCol; i++ {
		out[i*3+0] = uint32(local[i])
		if globalOcc != nil {
			out[i*3+1] = uint32(globalOcc[i])
			out[i*3+2] = uint32(globalRows[i])
		}
	}
	return out
}

// globalPhraseStats accumulates the per-column global occurrence and global
// row counts of the phrase (fts3_snippet.c fts3ExprGlobalHitsCb): every row
// whose scope matches contributes its phrase counts, the current row first.
func (t *FTS3Table) globalPhraseStats(phrase, scope QueryNode, side, nCol int, docID int64, gate QueryNode) (globalOcc, globalRows []int) {
	kind, terms := t.phraseDeferral(phrase, gate)
	if kind == phraseDeferAll {
		return deferredNDocStats(t.index.AllDocIDs(), nCol)
	}
	phraseNode := phrase
	scopeNode := scope
	if kind == phraseDeferSome {
		// A phrase mixing deferred and loaded tokens is counted through
		// its loaded tokens only (fts3.c:5968).
		phraseNode = phraseTermsNode(terms, t.tokenizer)
		scopeNode = phraseNode
	}
	addRow := func(d int64) {
		c := phraseCountsFor(t.index, d, phraseNode, scopeNode, side, nCol)
		if globalOcc == nil {
			globalOcc = make([]int, nCol)
			globalRows = make([]int, nCol)
		}
		for i, v := range c {
			globalOcc[i] += v
			if v > 0 {
				globalRows[i]++
			}
		}
	}
	if ScopeMatchesDoc(t.index, docID, scopeNode) {
		addRow(docID)
	}
	for _, d := range t.index.AllDocIDs() {
		if d == docID {
			continue
		}
		if ScopeMatchesDoc(t.index, d, scopeNode) {
			addRow(d)
		}
	}
	return globalOcc, globalRows
}

// deferredNDocStats applies C's sqlite3Fts3EvalPhraseStats shortcut: an
// all-deferred phrase whose parent is not NEAR is assumed to occur once in
// every column of every document (fts3.c:5964).
func deferredNDocStats(docIDs []int64, nCol int) (globalOcc, globalRows []int) {
	nDoc := len(docIDs)
	globalOcc = make([]int, nCol)
	globalRows = make([]int, nCol)
	for i := 0; i < nCol; i++ {
		globalOcc[i] = nDoc
		globalRows[i] = nDoc
	}
	return globalOcc, globalRows
}

// phraseTerm is one token of a MATCH phrase (a prefix wildcard matches a
// family of index terms).
type phraseTerm struct {
	text     string
	prefix   bool
	deferred bool
}

type deferredPhraseKind int

const (
	phraseDeferNone deferredPhraseKind = iota
	phraseDeferSome
	phraseDeferAll
)

// phraseDeferral classifies a phrase's tokens under C's deferred-token rule
// and returns the non-deferred terms for the partial case. Deferral is an
// AND/NEAR-cluster decision (fts3.c fts3EvalSelectDeferred): with no enclosing
// AND/NEAR there is nothing to defer against, and a NEAR parent keeps the
// gather-stats path because its global hits are trimmed by the NEAR distance.
func (t *FTS3Table) phraseDeferral(phrase, gate QueryNode) (deferredPhraseKind, []phraseTerm) {
	if _, ok := gate.(*NearNode); ok {
		return phraseDeferNone, nil
	}
	if !strings.EqualFold(t.moduleName, "fts4") || t.contentTable != "" {
		return phraseDeferNone, nil
	}
	terms := collectPhraseTerms(phrase)
	if len(terms) == 0 {
		return phraseDeferNone, nil
	}
	loaded := make([]phraseTerm, 0, len(terms))
	deferred := 0
	for _, term := range terms {
		if term.deferred {
			deferred++
		} else {
			loaded = append(loaded, term)
		}
	}
	if deferred == len(terms) {
		return phraseDeferAll, nil
	}
	if deferred > 0 {
		return phraseDeferSome, loaded
	}
	return phraseDeferNone, nil
}

// phraseTermsNode rebuilds the non-deferred tokens as a query node so the
// ordinary phrase-count path can count their potential occurrences. Those
// tokens are counted from content: their segment postings may have been lost
// with the same damaged block that made the partner token overflow-sized.
func phraseTermsNode(terms []phraseTerm, tok Tokenizer) QueryNode {
	if len(terms) == 1 {
		if terms[0].prefix {
			return &PrefixNode{Prefix: terms[0].text, Deferred: true, Tokenizer: tok}
		}
		return &TermNode{Term: terms[0].text, Deferred: true, Tokenizer: tok}
	}
	n := &PhraseNode{Terms: make([]string, 0, len(terms)), Prefixes: make([]bool, 0, len(terms)), Deferred: make([]bool, 0, len(terms)), Tokenizer: tok, FirstAt: -1}
	for _, term := range terms {
		n.Terms = append(n.Terms, term.text)
		n.Prefixes = append(n.Prefixes, term.prefix)
		n.Deferred = append(n.Deferred, true)
	}
	return n
}

// collectPhraseTerms unwraps column restrictions and returns the phrase's
// tokens in query order. A nil slice means an unrecognized node.
func collectPhraseTerms(node QueryNode) []phraseTerm {
	if cn, ok := node.(*ColumnNode); ok {
		return collectPhraseTerms(cn.Inner)
	}
	switch n := node.(type) {
	case *TermNode:
		return []phraseTerm{{text: n.Term, deferred: n.Deferred}}
	case *PrefixNode:
		return []phraseTerm{{text: n.Prefix, prefix: true, deferred: n.Deferred}}
	case *PhraseNode:
		out := make([]phraseTerm, 0, len(n.Terms))
		for i, term := range n.Terms {
			out = append(out, phraseTerm{
				text:     term,
				prefix:   i < len(n.Prefixes) && n.Prefixes[i],
				deferred: i < len(n.Deferred) && n.Deferred[i],
			})
		}
		return out
	}
	return nil
}

// termDoclistOverflows estimates the packed FTS3 doclist size of one token:
// a delta varint per docid, a column byte, and a position varint per posting.
const ftsDeferredDoclistBytes = 4096

func (t *FTS3Table) termDoclistOverflows(term phraseTerm) bool {
	key := contentDoclistKey{term: term.text, prefix: term.prefix}
	if overflow, ok := t.index.deferredDoclistOverflows[key]; ok {
		return overflow
	}
	overflow := t.estimateTermDoclistOverflows(term)
	if t.index.deferredDoclistOverflows == nil {
		t.index.deferredDoclistOverflows = make(map[contentDoclistKey]bool)
	}
	t.index.deferredDoclistOverflows[key] = overflow
	return overflow
}

// estimateTermDoclistOverflows computes the packed FTS3 doclist size of one
// token: a delta varint per docid, a column byte, and a position varint per
// posting.
func (t *FTS3Table) estimateTermDoclistOverflows(term phraseTerm) bool {
	size := 0
	for name, postings := range t.index.index {
		if term.prefix {
			if !strings.HasPrefix(name, term.text) {
				continue
			}
		} else if name != term.text {
			continue
		}
		size += packedDoclistBytes(postings)
		if size >= ftsDeferredDoclistBytes {
			return true
		}
	}
	// Postings may be missing or partial after a segment load failed; recover
	// the overflow decision from stored content. The estimate is cached on the
	// index so MATCH, which prepares the query once per row, rescans each term
	// at most once until the index changes.
	return termDoclistSizeFromContent(t.index, t.tokenizer, term) >= ftsDeferredDoclistBytes
}

func packedDoclistBytes(postings []Posting) int {
	size, prevDoc := 0, int64(0)
	for i, p := range postings {
		delta := p.DocID - prevDoc
		if i == 0 {
			delta = p.DocID
		}
		size += fts3VarintLen(uint64(delta)) + 1 + fts3VarintLen(uint64(p.Position+2))
		prevDoc = p.DocID
	}
	return size
}

func fts3VarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// MatchInfoY computes the 'y' format values for one phrase: the per-column
// local hit counts for the current row (fts3_snippet.c fts3ExprLHits). Like
// 'x', phrases inside an unmatched AND/NEAR gate report zero local hits.
func (t *FTS3Table) MatchInfoY(phrase, scope QueryNode, side int, gate QueryNode, docID int64) []uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	nCol := len(t.columnNames)
	out := make([]uint32, nCol)
	c := localMatchInfoCounts(t.index, docID, phrase, scope, side, nCol, gate)
	for i := 0; i < nCol; i++ {
		out[i] = uint32(c[i])
	}
	return out
}

// MatchInfoDocLength returns the per-column token counts of a document for
// the matchinfo 'l' format (fts3_snippet.c FTS3_MATCHINFO_LENGTH).
func (t *FTS3Table) MatchInfoDocLength(docID int64) []uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	nCol := len(t.columnNames)
	c := DocTokenCounts(t.index.GetDoc(docID), t.tokenizer, nCol)
	out := make([]uint32, nCol)
	for i := 0; i < nCol; i++ {
		out[i] = uint32(c[i])
	}
	return out
}
