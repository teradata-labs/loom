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
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// ErrInvalidRef is returned for a ref that is not a valid branch name by the
// rules of git check-ref-format, or that git could read as an option.
var ErrInvalidRef = errors.New("workspace: invalid ref")

// ErrURLNotAllowed is returned for a repository URL whose scheme is not on the
// allow-list: https, ssh, and the scp-like user@host:path form. A file URL and
// a local path are allowed only when Pool.AllowLocal is set.
var ErrURLNotAllowed = errors.New("workspace: repository URL is not allowed")

// maxRefBytes and maxURLBytes bound what is put on a git command line.
const (
	maxRefBytes = 255
	maxURLBytes = 2048
)

// validateRef checks a branch name by the rules of git check-ref-format
// --branch, without running git. Manager.AddRepo calls it on the ref a user
// gave and on a ref read from a checkout or a remote; Pool calls it again
// before a ref reaches a git command line, because a ref also comes from
// stored rows.
//
// The rules: not empty; no leading '-' (git would read an option); no "..";
// no ASCII control character, space, '~', '^', ':', '?', '*', '[' or '\'; no
// leading or trailing '/', no "//"; no component that begins with '.' or ends
// with ".lock"; no trailing '.'; no "@{"; not "@" and not "HEAD".
func validateRef(ref string) error {
	bad := func(why string) error {
		return fmt.Errorf("%w: %s", ErrInvalidRef, why)
	}
	switch {
	case ref == "":
		return bad("empty")
	case len(ref) > maxRefBytes:
		return bad("too long")
	case strings.HasPrefix(ref, "-"):
		return bad("begins with '-'")
	case ref == "@" || ref == "HEAD":
		return bad("reserved name")
	case strings.Contains(ref, ".."):
		return bad("contains \"..\"")
	case strings.Contains(ref, "@{"):
		return bad("contains \"@{\"")
	case strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, "//"):
		return bad("empty path component")
	case strings.HasSuffix(ref, "."):
		return bad("ends with '.'")
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(` ~^:?*[\`, r) {
			return bad("contains a character git does not allow in a ref")
		}
	}
	for _, part := range strings.Split(ref, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return bad("a component begins with '.' or ends with \".lock\"")
		}
	}
	return nil
}

// scpLike is the user@host:path form of an ssh remote. The user and the host
// begin with a letter or digit, so neither can be read as an option by ssh.
var scpLike = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*@[A-Za-z0-9][A-Za-z0-9.-]*:(.+)$`)

// transportHelper is git's <helper>::<address> form, which runs the program
// git-remote-<helper>. "ext::" runs any command.
var transportHelper = regexp.MustCompile(`^[A-Za-z0-9+.-]+::`)

// validateURL checks a repository URL before it reaches git clone.
// Pool.EnsureClone calls it on every URL; Manager.AddRepo and the open check
// call it first so that nothing is written for a refused URL.
//
// Allowed: https://host/..., ssh://[user@]host/..., and user@host:path. With
// allowLocal: file://... and a local path as well. Never allowed: plain http
// and git (no transport security), a transport helper, a leading '-', and any
// whitespace or control character.
func validateURL(raw string, allowLocal bool) error {
	bad := func(why string) error {
		return fmt.Errorf("%w: %s", ErrURLNotAllowed, why)
	}
	switch {
	case raw == "":
		return bad("empty")
	case len(raw) > maxURLBytes:
		return bad("too long")
	case strings.HasPrefix(raw, "-"):
		return bad("begins with '-'")
	case transportHelper.MatchString(raw):
		return bad("transport helpers are not allowed")
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f {
			return bad("contains whitespace or a control character")
		}
	}

	if i := strings.Index(raw, "://"); i >= 0 {
		scheme := strings.ToLower(raw[:i])
		switch scheme {
		case "https", "ssh":
			u, err := url.Parse(raw)
			if err != nil {
				return bad("cannot be parsed")
			}
			host := u.Hostname()
			if host == "" || strings.HasPrefix(host, "-") {
				return bad("no valid host")
			}
			if strings.HasPrefix(u.User.Username(), "-") {
				return bad("no valid user")
			}
			return nil
		case "file":
			if allowLocal {
				return nil
			}
			return bad("file URLs are not enabled")
		default:
			return bad("scheme " + scheme + " is not on the allow-list")
		}
	}

	if m := scpLike.FindStringSubmatch(raw); m != nil {
		if strings.HasPrefix(m[1], "-") {
			return bad("path begins with '-'")
		}
		return nil
	}
	if allowLocal {
		return nil
	}
	return bad("not an https or ssh remote")
}
