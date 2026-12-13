// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package workspace

import (
	"encoding/json"
	"path"
	"regexp"
	"sort"
	"strings"
)

// ParsedMarkdown is what the store reads from a note's Markdown.
type ParsedMarkdown struct {
	Frontmatter map[string]string // simple key: value pairs; lists are kept as their raw text
	Title       string            // frontmatter title, else the first # heading
	Links       []NoteLink        // wikilinks, embeds and tags (SourceNoteID unset)
}

var (
	wikiLinkRe = regexp.MustCompile(`(!?)\[\[([^\]\|#\^]+)(?:[#\^][^\]\|]*)?(?:\|[^\]]*)?\]\]`)
	tagRe      = regexp.MustCompile(`(?:^|[\s(])#([A-Za-z][\w/-]*)`)
	headingRe  = regexp.MustCompile(`(?m)^#\s+(.+?)\s*#*\s*$`)
	fenceRe    = regexp.MustCompile("(?s)```.*?```|~~~.*?~~~")
	inlineRe   = regexp.MustCompile("`[^`\n]*`")
)

// ParseMarkdown reads YAML-style frontmatter, the title, [[wikilinks]],
// ![[embeds]] and #tags, the way Obsidian does. Code blocks and inline code
// are ignored when looking for links and tags.
func ParseMarkdown(md string) ParsedMarkdown {
	p := ParsedMarkdown{Frontmatter: map[string]string{}}
	body := md
	if fm, rest, ok := splitFrontmatter(md); ok {
		body = rest
		// Loom Desktop writes frontmatter as a JSON object; Obsidian as YAML.
		var obj map[string]any
		if trimmed := strings.TrimSpace(fm); strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &obj) == nil {
			for k, v := range obj {
				switch x := v.(type) {
				case string:
					p.Frontmatter[k] = x
				case nil:
					p.Frontmatter[k] = ""
				default:
					b, _ := json.Marshal(x)
					p.Frontmatter[k] = string(b)
				}
			}
			fm = ""
		}
		for _, line := range strings.Split(fm, "\n") {
			k, v, found := strings.Cut(line, ":")
			if !found || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "-") {
				continue
			}
			p.Frontmatter[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	if t := p.Frontmatter["title"]; t != "" {
		p.Title = t
	} else if m := headingRe.FindStringSubmatch(body); m != nil {
		p.Title = strings.TrimSpace(m[1])
	}

	scan := inlineRe.ReplaceAllString(fenceRe.ReplaceAllString(body, ""), "")
	seen := map[string]bool{}
	add := func(kind, name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[kind+"\x00"+name] {
			return
		}
		seen[kind+"\x00"+name] = true
		p.Links = append(p.Links, NoteLink{Kind: kind, TargetName: name})
	}
	for _, m := range wikiLinkRe.FindAllStringSubmatch(scan, -1) {
		kind := "wikilink"
		if m[1] == "!" {
			kind = "embed"
		}
		add(kind, m[2])
	}
	for _, m := range tagRe.FindAllStringSubmatch(scan, -1) {
		add("tag", m[1])
	}
	if tags, ok := p.Frontmatter["tags"]; ok {
		for _, t := range strings.FieldsFunc(strings.Trim(tags, "[]"), func(r rune) bool { return r == ',' || r == ' ' }) {
			add("tag", strings.TrimPrefix(strings.Trim(t, `"'`), "#"))
		}
	}
	sort.SliceStable(p.Links, func(i, j int) bool {
		if p.Links[i].Kind != p.Links[j].Kind {
			return p.Links[i].Kind < p.Links[j].Kind
		}
		return p.Links[i].TargetName < p.Links[j].TargetName
	})
	return p
}

// FrontmatterJSON renders the parsed frontmatter as a JSON object.
func (p ParsedMarkdown) FrontmatterJSON() string {
	b, err := json.Marshal(p.Frontmatter)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func splitFrontmatter(md string) (fm, rest string, ok bool) {
	s := strings.ReplaceAll(md, "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return "", md, false
	}
	end := strings.Index(s[4:], "\n---")
	if end < 0 {
		return "", md, false
	}
	fm = s[4 : 4+end]
	rest = strings.TrimPrefix(s[4+end+4:], "\n")
	return fm, rest, true
}

// NoteTitle picks a note's title: the given one, else the Markdown's, else
// the file name without its extension.
func NoteTitle(given, md, notePath string) string {
	if t := strings.TrimSpace(given); t != "" {
		return t
	}
	if t := ParseMarkdown(md).Title; t != "" {
		return t
	}
	return strings.TrimSuffix(path.Base(NormalizeNotePath(notePath)), ".md")
}

// NormalizeNotePath makes a vault-relative path with forward slashes and a
// .md extension. It rejects nothing; the caller validates emptiness.
func NormalizeNotePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, `\`, "/"))
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" || p == "." {
		return ""
	}
	if !strings.HasSuffix(strings.ToLower(p), ".md") {
		p += ".md"
	}
	return p
}

// LinkKey is how a [[wikilink]] target is matched to a note: by file name
// without extension, case-insensitively, the way Obsidian resolves links.
func LinkKey(nameOrPath string) string {
	n := strings.ReplaceAll(strings.TrimSpace(nameOrPath), `\`, "/")
	n = strings.TrimSuffix(path.Base(n), ".md")
	return strings.ToLower(n)
}
