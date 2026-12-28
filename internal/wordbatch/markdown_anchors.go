package wordbatch

import (
	"context"
	"fmt"
	"html"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

var (
	markdownHTMLTag       = regexp.MustCompile(`(?s)<!--.*?(?:-->|$)|<([a-zA-Z][a-zA-Z0-9:_-]*)(\s+(?:[^"'<>]|"[^"]*"|'[^']*')*)?/?>`)
	markdownHTMLAttribute = regexp.MustCompile(`([^\s"'<>/=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+)))?`)
	markdownHeadingSuffix = regexp.MustCompile(`-[0-9]+$`)
)

// Protect automatic anchors for fragment links within this file. Duplicate
// headings share a base slug and can also be addressed by a numbered suffix.
// Keep every candidate when the renderer's choice of heading is ambiguous.
func markdownAnchors(ctx context.Context, root ast.Node, source []byte, filename string) (map[ast.Node]bool, []string, error) {
	var headings []*ast.Heading
	fragments := make(map[string]bool)
	explicit := make(map[string]bool)
	addLink := func(destination string) {
		link, err := url.Parse(destination)
		if err != nil || link.Fragment == "" || link.Scheme != "" || link.Host != "" {
			return
		}
		if link.Path == "" || strings.EqualFold(path.Clean(link.Path), filename) {
			fragments[link.Fragment] = true
		}
	}
	readHTML := func(segments *text.Segments) {
		var raw strings.Builder
		for i := range segments.Len() {
			segment := segments.At(i)
			raw.Write(segment.Value(source))
		}
		for _, tag := range markdownHTMLTag.FindAllStringSubmatch(raw.String(), -1) {
			for _, fields := range markdownHTMLAttribute.FindAllStringSubmatch(tag[2], -1) {
				attr := strings.ToLower(fields[1])
				value := html.UnescapeString(fields[2] + fields[3] + fields[4])
				if attr == "id" || (attr == "name" && strings.EqualFold(tag[1], "a")) {
					explicit[value] = true
				}
				if attr == "href" && strings.EqualFold(tag[1], "a") {
					addLink(value)
				}
			}
		}
	}
	err := ast.Walk(root, func(node ast.Node, enter bool) (ast.WalkStatus, error) {
		if err := ctx.Err(); err != nil {
			return ast.WalkStop, err
		}
		if !enter {
			return ast.WalkContinue, nil
		}
		switch value := node.(type) {
		case *ast.Heading:
			headings = append(headings, value)
		case *ast.Link:
			addLink(markdownPlainText(value.Destination))
		case *ast.RawHTML:
			readHTML(value.Segments)
		case *ast.HTMLBlock:
			if value.HTMLBlockType != ast.HTMLBlockType1 {
				readHTML(value.Lines())
			}
		}
		return ast.WalkContinue, nil
	})
	if err != nil || len(fragments) == 0 {
		return nil, nil, err
	}

	bySlug := make(map[string][]int)
	byID := make(map[string]int)
	nextSuffix := make(map[string]int)
	var automatic []int
	for i, heading := range headings {
		if value, ok := heading.AttributeString("id"); ok {
			if id, ok := value.([]byte); ok {
				explicit[string(id)] = true
				continue
			}
		}
		base := markdownSlug(markdownHeadingText(heading, source))
		id := base
		for byID[id] != 0 {
			nextSuffix[base]++
			id = base + "-" + strconv.Itoa(nextSuffix[base])
		}
		bySlug[base] = append(bySlug[base], i)
		byID[id] = i + 1
		automatic = append(automatic, i)
	}
	var keys []string
	for key := range fragments {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	keep := make(map[ast.Node]bool)
	matchedSlugs := make(map[string]bool)
	var resolution []string
	keepAll := false
	for _, fragment := range keys {
		base := markdownHeadingSuffix.ReplaceAllString(fragment, "")
		if len(bySlug[fragment]) == 0 && len(bySlug[base]) == 0 && byID[fragment] == 0 && !explicit[fragment] {
			// An unrecognized slug can come from another renderer. Its target
			// may be any heading that relies on an automatically assigned ID.
			keepAll = true
		}
		matchedSlugs[fragment], matchedSlugs[base] = true, true
		if index := byID[fragment]; index != 0 {
			keep[headings[index-1]] = true
		}
		resolution = append(resolution, fmt.Sprintf("%q:%d", fragment, byID[fragment]))
	}
	keys = keys[:0]
	for slug := range matchedSlugs {
		keys = append(keys, slug)
	}
	slices.Sort(keys)
	for _, slug := range keys {
		for _, index := range bySlug[slug] {
			keep[headings[index]] = true
		}
		resolution = append(resolution, fmt.Sprintf("%q:%v", slug, bySlug[slug]))
	}
	if keepAll {
		for _, index := range automatic {
			keep[headings[index]] = true
		}
	}
	return keep, resolution, ctx.Err()
}

func markdownSlug(heading string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return '-'
		case unicode.IsLetter(r), unicode.IsNumber(r), unicode.IsMark(r), r == '-', r == '_':
			return unicode.ToLower(r)
		default:
			return -1
		}
	}, strings.TrimSpace(heading))
}
