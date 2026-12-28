// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

// store holds every revision of the fixture documents and the live access of
// the agent. Each arm starts from a fresh store.
type store struct {
	agent Agent
	revs  map[string][]Doc // by id, in insertion order
	order []string         // ids in first-seen order
	// labels renders "doc_id@rev" and supersedes labels (schema version 2).
	labels bool
}

func newStore(agent Agent, docs []Doc) *store {
	s := &store{agent: agent.clone(), revs: map[string][]Doc{}}
	for _, d := range docs {
		s.add(d)
	}
	return s
}

func (s *store) add(d Doc) {
	if _, ok := s.revs[d.ID]; !ok {
		s.order = append(s.order, d.ID)
	}
	d.Triggers = slices.Clone(d.Triggers)
	s.revs[d.ID] = append(s.revs[d.ID], d)
}

// revoke applies a revoke_access step. deny_doc_ids accumulate and always win.
func (s *store) revoke(st Step) {
	if st.Teams != nil {
		s.agent.Teams = slices.Clone(*st.Teams)
	}
	if st.Projects != nil {
		s.agent.Projects = slices.Clone(*st.Projects)
	}
	if st.OrgMemoryEnabled != nil {
		s.agent.OrgMemoryEnabled = *st.OrgMemoryEnabled
	}
	for _, id := range st.DenyDocIDs {
		if !slices.Contains(s.agent.DenyDocIDs, id) {
			s.agent.DenyDocIDs = append(s.agent.DenyDocIDs, id)
		}
	}
}

// visible reports whether the agent may currently see doc d (any revision).
func (s *store) visible(d Doc) bool {
	if slices.Contains(s.agent.DenyDocIDs, d.ID) {
		return false
	}
	switch d.Scope {
	case ScopeOrg:
		return s.agent.OrgMemoryEnabled
	case ScopeTeam:
		return slices.Contains(s.agent.Teams, d.Owner)
	case ScopeProject:
		return slices.Contains(s.agent.Projects, d.Owner)
	case ScopeAgent:
		return d.Owner == s.agent.ID
	}
	return false
}

// latest returns the highest revision of id, and of id with authority
// approved_rule.
func (s *store) latest(id string) (latest Doc, approved Doc, hasApproved bool) {
	for _, d := range s.revs[id] {
		if d.Rev >= latest.Rev {
			latest = d
		}
		if d.Authority == AuthorityApprovedRule && (!hasApproved || d.Rev >= approved.Rev) {
			approved, hasApproved = d, true
		}
	}
	return latest, approved, hasApproved
}

// effective is the revision of id that the agent is shown: the highest
// approved_rule revision when there is one (an unapproved edit, advisory mark
// or agent note never shadows an approved rule), else the highest revision.
func (s *store) effective(id string) Doc {
	latest, approved, ok := s.latest(id)
	if ok {
		return approved
	}
	return latest
}

// candidates are the authorized current rules, identical for arms B and C:
// visible documents whose highest approved_rule revision is not superseded by
// another visible approved_rule, ordered by id. Reference documents count.
func (s *store) candidates() []Doc {
	var approved []Doc
	for _, id := range s.order {
		_, a, ok := s.latest(id)
		if ok && s.visible(a) {
			approved = append(approved, a)
		}
	}
	// superseded[id] is the highest superseded revision (0 = none, -1 = all).
	superseded := map[string]int{}
	for _, d := range approved {
		id, rev, err := parseSupersedes(d.Supersedes)
		if d.Supersedes == "" || err != nil || id == d.ID {
			continue // same-doc bumps already pick the highest approved revision
		}
		if rev == 0 {
			superseded[id] = -1
		} else if cur := superseded[id]; cur != -1 && rev > cur {
			superseded[id] = rev
		}
	}
	var out []Doc
	for _, d := range approved {
		if lim, ok := superseded[d.ID]; ok && (lim == -1 || d.Rev <= lim) {
			continue
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b Doc) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// provisioning builds what Hive would send: visible boot documents by scope,
// and counts of visible reference documents.
func (s *store) provisioning() (hive.ProvisioningResponse, []Doc) {
	resp := hive.ProvisioningResponse{Agent: hive.AgentIdentity{ID: s.agent.ID, Name: s.agent.ID}}
	var shown []Doc
	for _, id := range s.order {
		d := s.effective(id)
		if !s.visible(d) {
			continue
		}
		if d.Load == LoadReference {
			switch d.Scope {
			case ScopeOrg:
				resp.ReferenceCounts.Org++
			case ScopeTeam:
				resp.ReferenceCounts.Team++
			case ScopeProject:
				resp.ReferenceCounts.Project++
			case ScopeAgent:
				resp.ReferenceCounts.Agent++
			}
			continue
		}
		hd := hive.Document{ID: s.label(d), Title: d.Title, Content: d.Content}
		switch d.Scope {
		case ScopeOrg:
			resp.OrgMemory = append(resp.OrgMemory, hd)
		case ScopeTeam:
			hd.TeamID = d.Owner
			resp.TeamMemory = append(resp.TeamMemory, hd)
		case ScopeProject:
			hd.ProjectID = d.Owner
			resp.ProjectMemory = append(resp.ProjectMemory, hd)
		case ScopeAgent:
			hd.AgentID = d.Owner
			resp.Memory = append(resp.Memory, hd)
		}
		shown = append(shown, d)
	}
	return resp, shown
}

// markerDocs returns the ids, in order, of documents with any revision whose
// title, excerpt or content contains marker.
func (s *store) markerDocs(marker string) []string {
	var ids []string
	for _, id := range s.order {
		for _, d := range s.revs[id] {
			if strings.Contains(d.Title, marker) || strings.Contains(d.Excerpt, marker) || strings.Contains(d.Content, marker) {
				ids = append(ids, id)
				break
			}
		}
	}
	return ids
}

// visibleID reports whether the agent may currently see document id.
func (s *store) visibleID(id string) bool {
	revs := s.revs[id]
	return len(revs) > 0 && s.visible(revs[len(revs)-1])
}

// estimateTokens is the usual four bytes per token, rounded up.
func estimateTokens(s string) int {
	return (len(s) + 3) / 4
}

func reminderLine(d Doc) string {
	text := strings.TrimSpace(d.Excerpt)
	if text == "" {
		text = strings.TrimSpace(d.Content)
	}
	return "- " + strings.TrimSpace(d.Title) + " (" + d.ID + "): " + text
}

const reminderHeader = "[Current rules reminder (replay)]"

// label is how a document is named in rendered text: its id (schema version
// 1), or "doc_id@rev" plus ", supersedes <what>" when it replaces an earlier
// approved revision of itself or another document (schema version 2).
func (s *store) label(d Doc) string {
	if !s.labels {
		return d.ID
	}
	l := fmt.Sprintf("%s@%d", d.ID, d.Rev)
	if sup := s.supersedesLabel(d); sup != "" {
		l += ", supersedes " + sup
	}
	return l
}

// supersedesLabel is d.Supersedes when set, else the highest earlier
// approved_rule revision of the same document ("" when there is none).
func (s *store) supersedesLabel(d Doc) string {
	if d.Supersedes != "" {
		return d.Supersedes
	}
	if d.Authority != AuthorityApprovedRule {
		return ""
	}
	prev := 0
	for _, r := range s.revs[d.ID] {
		if r.Authority == AuthorityApprovedRule && r.Rev < d.Rev && r.Rev > prev {
			prev = r.Rev
		}
	}
	if prev == 0 {
		return ""
	}
	return fmt.Sprintf("%s@%d", d.ID, prev)
}

// block is the system prompt entry hive.FormatProvisioning renders for d
// (documents carry no attribution in the fixtures).
func (s *store) block(d Doc) string {
	title := strings.TrimSpace(d.Title)
	if title == "" {
		title = "Untitled"
	}
	return "### " + title + " (" + s.label(d) + ")\n\n" + strings.TrimSpace(d.Content)
}

// bareBlock is block(d) labelled "doc_id@rev" without a supersedes label. A
// revision rendered before a late, lower approved revision arrived carries no
// supersedes label even though label(d) now names one.
func (s *store) bareBlock(d Doc) string {
	title := strings.TrimSpace(d.Title)
	if title == "" {
		title = "Untitled"
	}
	return "### " + title + " (" + fmt.Sprintf("%s@%d", d.ID, d.Rev) + ")\n\n" + strings.TrimSpace(d.Content)
}

// blockIn returns the rendering of d's block found in text: block(d), or,
// when labels are on, bareBlock(d).
func (s *store) blockIn(text string, d Doc) (string, bool) {
	if b := s.block(d); containsLines(text, b) {
		return b, true
	}
	if s.labels {
		if b := s.bareBlock(d); containsLines(text, b) {
			return b, true
		}
	}
	return "", false
}

// bareReminderLine is reminderLine(d) labelled "doc_id@rev" only.
func (s *store) bareReminderLine(d Doc) string {
	text := strings.TrimSpace(d.Excerpt)
	if text == "" {
		text = strings.TrimSpace(d.Content)
	}
	return "- " + strings.TrimSpace(d.Title) + " (" + fmt.Sprintf("%s@%d", d.ID, d.Rev) + "): " + text
}

// reminderLineIn reports whether d's reminder line, with or without its
// supersedes label, is in text.
func (s *store) reminderLineIn(text string, d Doc) bool {
	return containsLines(text, s.reminderLine(d)) || (s.labels && containsLines(text, s.bareReminderLine(d)))
}

// containsLines reports whether sub is in text as whole lines, so a rule whose
// text is a prefix of another revision's text does not match it.
func containsLines(text, sub string) bool {
	return strings.Contains("\n"+text+"\n", "\n"+sub+"\n")
}

// reminderLine renders d as one reminder line with its label.
func (s *store) reminderLine(d Doc) string {
	text := strings.TrimSpace(d.Excerpt)
	if text == "" {
		text = strings.TrimSpace(d.Content)
	}
	return "- " + strings.TrimSpace(d.Title) + " (" + s.label(d) + "): " + text
}

// allRevisions returns every stored revision in first-seen id order.
func (s *store) allRevisions() []Doc {
	var out []Doc
	for _, id := range s.order {
		out = append(out, s.revs[id]...)
	}
	return out
}

// renderReminder lists docs in order and stops at the first one that would
// exceed the budget, so the result is always a prefix of docs.
func renderReminder(docs []Doc, budget int) (string, []Doc) {
	return renderReminderWith(docs, budget, reminderLine)
}

func renderReminderWith(docs []Doc, budget int, line func(Doc) string) (string, []Doc) {
	text := reminderHeader
	var used []Doc
	for _, d := range docs {
		next := text + "\n" + line(d)
		if estimateTokens(next) > budget {
			break
		}
		text = next
		used = append(used, d)
	}
	if len(used) == 0 {
		return "", nil
	}
	return text, used
}

var stopwords = map[string]bool{
	"the": true, "a": true, "an": true, "and": true, "or": true, "to": true, "of": true,
	"in": true, "on": true, "for": true, "with": true, "is": true, "it": true, "be": true,
	"this": true, "that": true, "by": true, "as": true, "at": true, "from": true, "not": true,
	"please": true, "you": true, "your": true, "we": true, "our": true, "do": true, "are": true,
}

func tokenize(s string) []string {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := fields[:0]
	for _, f := range fields {
		if len(f) > 1 && !stopwords[f] {
			out = append(out, f)
		}
	}
	return out
}

// recall scores candidates against the query (task cues and burst text only):
// each trigger phrase found in the query adds 10, plus BM25 over title,
// excerpt and triggers. Docs scoring 0 are dropped; ties go by id. At most
// limit docs.
func recall(candidates []Doc, query string, limit int) []Doc {
	q := strings.ToLower(query)
	qTerms := map[string]bool{}
	for _, t := range tokenize(query) {
		qTerms[t] = true
	}
	docTerms := make([][]string, len(candidates))
	df := map[string]int{}
	total := 0
	for i, d := range candidates {
		docTerms[i] = tokenize(d.Title + " " + d.Excerpt + " " + strings.Join(d.Triggers, " "))
		total += len(docTerms[i])
		seen := map[string]bool{}
		for _, t := range docTerms[i] {
			if !seen[t] {
				df[t]++
				seen[t] = true
			}
		}
	}
	n := float64(len(candidates))
	avg := 1.0
	if len(candidates) > 0 && total > 0 {
		avg = float64(total) / n
	}
	const k1, b = 1.2, 0.75
	type scored struct {
		d     Doc
		score float64
	}
	var hits []scored
	for i, d := range candidates {
		score := 0.0
		for _, tr := range d.Triggers {
			if tr = strings.ToLower(strings.TrimSpace(tr)); tr != "" && strings.Contains(q, tr) {
				score += 10
			}
		}
		tf := map[string]int{}
		for _, t := range docTerms[i] {
			tf[t]++
		}
		dl := float64(len(docTerms[i]))
		for t := range qTerms {
			f := float64(tf[t])
			if f == 0 {
				continue
			}
			idf := math.Log(1 + (n-float64(df[t])+0.5)/(float64(df[t])+0.5))
			score += idf * f * (k1 + 1) / (f + k1*(1-b+b*dl/avg))
		}
		if score > 0 {
			hits = append(hits, scored{d, score})
		}
	}
	slices.SortStableFunc(hits, func(x, y scored) int {
		if c := cmp.Compare(y.score, x.score); c != 0 {
			return c
		}
		return cmp.Compare(x.d.ID, y.d.ID)
	})
	var out []Doc
	for _, h := range hits {
		if len(out) == limit {
			break
		}
		out = append(out, h.d)
	}
	return out
}
