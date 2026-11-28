package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"marketplace/internal/skillvalidation"
)

// What the security audit of one skill or agent sends to the model, and how it
// is split over requests.
//
// Every text byte that is published is audited: nothing is truncated. When the
// material of one item does not fit one request it is split over several, each
// carrying the item header, and the verdict is the worst of them. Above a
// ceiling the audit does not run at all and, with the gate on, the change is
// held for an admin. Binary files cannot be audited; they are named, and with
// the gate on a change that contains one is held for an admin as well.
//
// Content under audit is written by whoever authored the item, so it may try
// to talk to the auditor. Each piece of it is wrapped in delimiters carrying a
// random per-request nonce (see untrustedContentRules in skillvalidation),
// which the content cannot know and so cannot close or imitate.

const (
	// auditRequestTextBudget is how many bytes of item text one audit request
	// carries. The default model (claude-sonnet-4-6, see ANTHROPIC_MODEL) takes
	// 200k input tokens; 150 KB of text is roughly 40-50k tokens for code and
	// English, which leaves wide room for text that tokenizes worse, the
	// system prompt and the reply.
	auditRequestTextBudget = 150 * 1024
	// auditItemTextCeiling bounds the text audited for one item. Above it the
	// audit does not run (it would take more than a dozen requests) and the
	// change needs an admin.
	auditItemTextCeiling = 2 * 1024 * 1024
	// auditPartOverlap is how many bytes consecutive parts of a split file or
	// body share, so a short payload cut at a boundary is still seen whole in
	// one of the two parts.
	auditPartOverlap = 2 * 1024
	// auditSegmentOverhead is what one rendered block (label line and the two
	// delimiter lines) roughly adds to its text, for packing.
	auditSegmentOverhead = 256
	// auditMinSegmentRoom is the least room a request keeps for files and the
	// body, however large the header is.
	auditMinSegmentRoom = 16 * 1024

	// auditMaxConcurrentCalls caps audit requests in flight across the whole
	// process. Chunking turns one change into several requests; the cap keeps
	// a burst of edits from fanning out without bound.
	auditMaxConcurrentCalls = 3
	// auditCallTimeout bounds one audit request, retries included.
	auditCallTimeout = 120 * time.Second
	// auditItemTimeout bounds the whole audit of one item in the background:
	// all its requests one after another, plus waiting for a free call slot.
	auditItemTimeout = 30 * time.Minute

	// auditNeedsAdminSuffix ends the hold reason of a change that no automatic
	// check can pass (binary files, too much text). The retry loop skips such
	// holds: re-running the check cannot change the outcome, only cost API
	// calls. A content change starts a fresh check; an admin can publish.
	auditNeedsAdminSuffix = " — an admin must publish this change"
)

// auditCallSlots is the process-wide semaphore behind auditMaxConcurrentCalls.
var auditCallSlots = make(chan struct{}, auditMaxConcurrentCalls)

// callAuditClaude is callClaude for the skill and agent audit: it waits for a
// free call slot first, and bounds the call by auditCallTimeout.
func (a *App) callAuditClaude(ctx context.Context, system, user string) (string, error) {
	select {
	case auditCallSlots <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-auditCallSlots }()
	callCtx, cancel := context.WithTimeout(ctx, auditCallTimeout)
	defer cancel()
	return a.callClaude(callCtx, system, user, auditMaxTokens)
}

// auditField is one piece of the item header: a server-written label and an
// author-written value.
type auditField struct {
	label string
	value string
}

// auditSegment is one block of the splittable material: the body or a file.
type auditSegment struct {
	label  string
	text   string
	isBody bool
}

// auditMaterial is everything the audit of one item reads.
type auditMaterial struct {
	// intro is server-written: plugin and item names (slugs).
	intro string
	// noun names the item in notes ("skill", "agent").
	noun string
	// fields are sent with every request.
	fields []auditField
	// bodyLabel names the body in the note of a part that does not carry it.
	bodyLabel string
	// segments are the body first, then each text file.
	segments []auditSegment
	// binaries are the files that are not text and cannot be audited.
	binaries []SkillFile
}

// textBytes is the amount of author-written text the audit has to read.
func (m auditMaterial) textBytes() int {
	n := 0
	for _, f := range m.fields {
		n += len(f.value)
	}
	for _, s := range m.segments {
		n += len(s.text)
	}
	return n
}

// binaryPaths lists the binary files for a hold reason or finding, capped so a
// skill with many files still gets a readable line.
func (m auditMaterial) binaryPaths() string {
	const show = 10
	var names []string
	for i, f := range m.binaries {
		if i == show {
			names = append(names, fmt.Sprintf("and %d more", len(m.binaries)-show))
			break
		}
		names = append(names, f.Path)
	}
	return strings.Join(names, ", ")
}

// skillAuditMaterial collects what the audit of a skill reads. Whether a file
// is text is decided here again, by content: a row stored as binary whose
// bytes are text (uploaded before the server decided, say) is audited as text.
func skillAuditMaterial(t auditTarget, files []SkillFile) auditMaterial {
	m := auditMaterial{
		intro:     fmt.Sprintf("Plugin: %s\nSkill name: %s\n", t.PluginName, strings.TrimSpace(t.SkillName)),
		noun:      "skill",
		bodyLabel: "SKILL.md body",
		fields:    []auditField{{"Description", strings.TrimSpace(t.Description)}},
	}
	if extra := strings.TrimSpace(t.ExtraFrontmatter); extra != "" {
		m.fields = append(m.fields, auditField{"Extra frontmatter (YAML, appended to SKILL.md frontmatter)", extra})
	}
	m.segments = append(m.segments, auditSegment{label: "SKILL.md body", text: t.Body, isBody: true})
	for _, f := range files {
		text, ok := auditFileText(f)
		if !ok {
			m.binaries = append(m.binaries, f)
			continue
		}
		m.segments = append(m.segments, auditSegment{
			label: fmt.Sprintf("Supporting file: %s (%d bytes)", f.Path, len(text)),
			text:  text,
		})
	}
	return m
}

// auditFileText returns a file's content as text, or false when it is not
// text. A stored-binary file (base64 in Content) counts as text when its bytes
// pass isTextContent; the stored flag alone is not trusted.
func auditFileText(f SkillFile) (string, bool) {
	if !f.IsBinary {
		return f.Content, true
	}
	data, err := base64.StdEncoding.DecodeString(f.Content)
	if err != nil || !isTextContent(data) {
		return "", false
	}
	return string(data), true
}

// agentAuditMaterial collects what the audit of an agent reads: its
// frontmatter values and its system prompt body.
func agentAuditMaterial(t auditTarget) auditMaterial {
	m := auditMaterial{
		intro: fmt.Sprintf("Plugin: %s\nAgent name: %s\nAgent type: %s:%s\n",
			t.PluginName, t.AgentName, t.PluginName, t.AgentName),
		noun:      "agent",
		bodyLabel: "system prompt body",
	}
	if strings.TrimSpace(t.Model) == "" {
		m.intro += "Model: (not set)\n"
	} else {
		m.fields = append(m.fields, auditField{"Model", t.Model})
	}
	if strings.TrimSpace(t.Tools) == "" {
		m.intro += "Tools: (not set)\n"
	} else {
		m.fields = append(m.fields, auditField{"Tools", t.Tools})
	}
	if extra := strings.TrimSpace(t.ExtraFrontmatter); extra != "" {
		m.fields = append(m.fields, auditField{"Further frontmatter (raw YAML)", extra})
	}
	m.fields = append(m.fields, auditField{"Description", strings.TrimSpace(t.Description)})
	m.segments = append(m.segments, auditSegment{label: "System prompt body", text: t.Body, isBody: true})
	return m
}

// requests renders the material as one or more request messages, each with
// its own nonce. budget is the text budget of one request; overlap is what
// consecutive parts of a split segment share.
func (m auditMaterial) requests(budget, overlap int) ([]string, error) {
	headerSize := 0
	for _, f := range m.fields {
		headerSize += len(f.value) + auditSegmentOverhead
	}
	room := budget - headerSize
	if room < auditMinSegmentRoom {
		room = auditMinSegmentRoom
	}
	parts := packAuditSegments(m.segments, room, overlap)
	out := make([]string, 0, len(parts))
	for i, part := range parts {
		msg, err := m.render(part, i+1, len(parts))
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, nil
}

// packAuditSegments distributes the segments over parts of at most room bytes
// (counting auditSegmentOverhead per block), in order. A segment that does not
// fit one part on its own is split into consecutive pieces labelled
// "part i of n". There is always at least one part.
func packAuditSegments(segments []auditSegment, room, overlap int) [][]auditSegment {
	var parts [][]auditSegment
	var cur []auditSegment
	used := 0
	for _, seg := range segments {
		pieces := []string{seg.text}
		if len(seg.text)+auditSegmentOverhead > room {
			pieces = splitAuditText(seg.text, room-auditSegmentOverhead, overlap)
		}
		for i, p := range pieces {
			piece := auditSegment{label: seg.label, text: p, isBody: seg.isBody}
			if len(pieces) > 1 {
				piece.label = fmt.Sprintf("%s — part %d of %d", seg.label, i+1, len(pieces))
			}
			size := len(p) + auditSegmentOverhead
			if used+size > room && len(cur) > 0 {
				parts = append(parts, cur)
				cur, used = nil, 0
			}
			cur = append(cur, piece)
			used += size
		}
	}
	if len(cur) > 0 || len(parts) == 0 {
		parts = append(parts, cur)
	}
	return parts
}

// splitAuditText cuts s into consecutive pieces of at most size bytes, each
// starting overlap bytes before the previous one ended. Cuts fall on rune
// boundaries, so every piece stays valid UTF-8, and together the pieces cover
// every byte of s.
func splitAuditText(s string, size, overlap int) []string {
	if size < 1 {
		size = 1
	}
	if overlap > size/4 {
		overlap = size / 4
	}
	var out []string
	start := 0
	for {
		end := start + size
		if end >= len(s) {
			return append(out, s[start:])
		}
		for end > start+1 && !utf8.RuneStart(s[end]) {
			end--
		}
		out = append(out, s[start:end])
		next := end - overlap
		for next > start && !utf8.RuneStart(s[next]) {
			next--
		}
		if next <= start {
			next = end
		}
		start = next
	}
}

// render writes one request message: the server-written intro, the part note,
// the header fields, the binary-file list and the part's segments, each piece
// of author-written text inside nonce delimiters.
func (m auditMaterial) render(part []auditSegment, i, n int) (string, error) {
	nonce, err := newAuditNonce()
	if err != nil {
		return "", err
	}
	open := "<<<UNTRUSTED " + nonce + ">>>"
	closing := "<<<END UNTRUSTED " + nonce + ">>>"
	var sb strings.Builder
	block := func(label, text string) error {
		// The nonce is 128 random bits chosen after the content was written;
		// content that contains it cannot be there by chance.
		if strings.Contains(text, nonce) {
			return errors.New("audited content contains the request's delimiter nonce")
		}
		fmt.Fprintf(&sb, "\n--- %s ---\n%s\n%s\n%s\n", label, open, text, closing)
		return nil
	}

	sb.WriteString(m.intro)
	if n > 1 {
		fmt.Fprintf(&sb, "\nThis request is part %d of %d of the material of this %s. Every part repeats the header; the rest is split between the parts.\n", i, n, m.noun)
	}
	for _, f := range m.fields {
		if err := block(f.label, f.value); err != nil {
			return "", err
		}
	}
	if len(m.binaries) > 0 {
		sb.WriteString("\n--- Binary files (contents not shown, cannot be checked) ---\n")
		for _, f := range m.binaries {
			fmt.Fprintf(&sb, "%s (%d bytes)\n", f.Path, f.SizeBytes)
		}
	}
	hasBody := false
	for _, seg := range part {
		hasBody = hasBody || seg.isBody
	}
	if !hasBody {
		fmt.Fprintf(&sb, "\n(The %s is reviewed in another part of this audit.)\n", m.bodyLabel)
	}
	for _, seg := range part {
		if err := block(seg.label, seg.text); err != nil {
			return "", err
		}
	}
	return sb.String(), nil
}

// newAuditNonce returns 128 random bits as hex, from crypto/rand. A var only
// so a test can force a known nonce; production code never reassigns it.
var newAuditNonce = func() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("audit nonce: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// mergeAuditReports combines the verdicts of the parts of one item: the
// highest score wins (with its summary), categories and findings are merged
// and identical ones kept once.
func mergeAuditReports(reports []*skillvalidation.AuditReport) skillvalidation.AuditReport {
	out := skillvalidation.AuditReport{Categories: []string{}, Findings: []skillvalidation.AuditFinding{}}
	seenCat := map[string]bool{}
	seenFinding := map[skillvalidation.AuditFinding]bool{}
	for i, r := range reports {
		if i == 0 || r.RiskScore > out.RiskScore {
			out.RiskScore = r.RiskScore
			out.Summary = r.Summary
		}
		for _, c := range r.Categories {
			if !seenCat[c] {
				seenCat[c] = true
				out.Categories = append(out.Categories, c)
			}
		}
		for _, f := range r.Findings {
			if !seenFinding[f] {
				seenFinding[f] = true
				out.Findings = append(out.Findings, f)
			}
		}
	}
	out.RiskLevel = skillvalidation.RiskLevelForScore(out.RiskScore)
	return out
}
