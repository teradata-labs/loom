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
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseMarkdown_ObsidianSyntax(t *testing.T) {
	p := ParseMarkdown("---\r\ntitle: \"Plan\"\r\ntags: [alpha, \"#beta\"]\r\n---\r\n" +
		"Links: [[Beta|the beta]], [[Gamma#Section]], [[Delta^block]], ![[img.png]], again [[Beta]].\n" +
		"Tags: #gamma/sub, not a tag: a#b, `#code` and `[[Code]]`.\n")
	assert.Equal(t, "Plan", p.Title)
	var got []string
	for _, l := range p.Links {
		got = append(got, l.Kind+":"+l.TargetName)
	}
	assert.Equal(t, []string{
		"embed:img.png",
		"tag:alpha", "tag:beta", "tag:gamma/sub",
		"wikilink:Beta", "wikilink:Delta", "wikilink:Gamma",
	}, got)
}

func TestNotePathsAndTitles(t *testing.T) {
	assert.Equal(t, "a/b.md", NormalizeNotePath(`\a\..\a\b`))
	assert.Equal(t, "", NormalizeNotePath("  "))
	assert.Equal(t, "Note.MD", NormalizeNotePath("Note.MD"))
	assert.Equal(t, "beta", LinkKey("Folder/Beta.md"))
	assert.Equal(t, "Heading", NoteTitle("", "intro\n# Heading\n", "x.md"))
	assert.Equal(t, "file", NoteTitle("", "no heading", "dir/file.md"))
	assert.Equal(t, "Given", NoteTitle(" Given ", "# Heading", "x.md"))
}

// Loom Desktop writes JSON frontmatter.
func TestParseMarkdown_JSONFrontmatter(t *testing.T) {
	p := ParseMarkdown("---\n{\n  \"id\": \"n-1\",\n  \"title\": \"sess_0fdf894c\",\n  \"version\": 1,\n  \"tags\": [\"a\"]\n}\n---\nLoom ID: sess_0fdf894c\n")
	assert.Equal(t, "sess_0fdf894c", p.Title)
	assert.Equal(t, "n-1", p.Frontmatter["id"])
	assert.Equal(t, "1", p.Frontmatter["version"])
	assert.Equal(t, `["a"]`, p.Frontmatter["tags"])
	assert.Equal(t, []NoteLink{{Kind: "tag", TargetName: "a"}}, p.Links)
}
