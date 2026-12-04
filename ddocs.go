// ddoc — DevDocs in your terminal. Fetches DevDocs' public JSON, caches it,
// fuzzy-matches an entry, converts the HTML fragment to markdown and pipes it
// to a renderer (glow by default). Stdlib only.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const usageText = `ddoc - DevDocs in your terminal (renders via glow)

usage:
  ddoc <docset> <query...>     ddoc rust hashmap insert
  ddoc <docset>:<query>        ddoc nim:tables
  ddoc ls [filter]             list docsets (* = downloaded)
  ddoc update <docset>         re-download a docset

flags (anywhere on the line):
  -l      list matches instead of showing one
  -n N    show the Nth match (numbers as printed by -l)
  -f      whole page instead of just the matching section
  -r      raw markdown (automatic when stdout is not a terminal)
  -p      pager mode (glow -p)

env:
  DDOC_RENDERER  renderer command reading markdown on stdin (default: glow)
  DDOC_DOCSET    docset to use when the first argument isn't one
  DDOC_MIRROR    base URL of a self-hosted DevDocs, e.g. http://localhost:9292/docs
`

type Doc struct {
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	Type    string `json:"type"`
	Version string `json:"version"`
}

type Entry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
}

type opts struct {
	list, full, raw, pager bool
	n                      int
}

var aliases = map[string]string{
	"c++": "cpp", "js": "javascript", "ts": "typescript", "py": "python",
	"golang": "go", "node": "node", "k8s": "kubernetes", "pg": "postgresql",
}

func die(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "ddoc: "+f+"\n", a...)
	os.Exit(1)
}

// ---------- fetching & cache ----------

func cacheDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "ddoc")
}

func docsURL() string {
	if m := os.Getenv("DDOC_MIRROR"); m != "" {
		return strings.TrimRight(m, "/") + "/docs.json"
	}
	return "https://devdocs.io/docs/docs.json"
}

func docURL(slug, file string) string {
	if m := os.Getenv("DDOC_MIRROR"); m != "" {
		return strings.TrimRight(m, "/") + "/" + slug + "/" + file
	}
	return "https://documents.devdocs.io/" + slug + "/" + file
}

func fetch(u string) ([]byte, error) {
	fmt.Fprintf(os.Stderr, "ddoc: downloading %s\n", u)
	c := &http.Client{Timeout: 3 * time.Minute}
	resp, err := c.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: %s", u, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// cached returns the file at path, downloading from u if missing or older than
// maxAge (0 = never expires). A stale copy is used if the download fails.
func cached(path, u string, maxAge time.Duration) ([]byte, error) {
	if fi, err := os.Stat(path); err == nil && (maxAge == 0 || time.Since(fi.ModTime()) < maxAge) {
		return os.ReadFile(path)
	}
	b, err := fetch(u)
	if err != nil {
		if old, e2 := os.ReadFile(path); e2 == nil {
			return old, nil
		}
		return nil, err
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
	return b, nil
}

func loadDocs() []Doc {
	b, err := cached(filepath.Join(cacheDir(), "docs.json"), docsURL(), 7*24*time.Hour)
	if err != nil {
		die("%v", err)
	}
	var docs []Doc
	if err := json.Unmarshal(b, &docs); err != nil {
		die("bad docs.json: %v", err)
	}
	return docs
}

func resolve(docs []Doc, name string) (Doc, bool) {
	n := strings.ToLower(name)
	if a, ok := aliases[n]; ok {
		n = a
	}
	for _, d := range docs {
		if d.Slug == n {
			return d, true
		}
	}
	for _, d := range docs { // "python" -> "python~3.12" (first = newest in docs.json)
		if strings.HasPrefix(d.Slug, n+"~") || strings.ToLower(d.Name) == n {
			return d, true
		}
	}
	return Doc{}, false
}

// ---------- search ----------

func subseq(s, t string) bool {
	i := 0
	for _, r := range s {
		if i < len(t) && rune(t[i]) == r {
			i++
		}
	}
	return i == len(t)
}

func score(name, typ string, toks []string, joined string) int {
	if len(toks) == 0 {
		return 0
	}
	last := name
	if i := strings.LastIndexAny(name, ":./#"); i >= 0 && i+1 < len(name) {
		last = name[i+1:]
	}
	hay := name + " " + typ
	s := 0
	for _, t := range toks {
		switch {
		case strings.Contains(name, t):
			s += 20
			if strings.HasPrefix(last, t) {
				s += 20
			}
		case strings.Contains(hay, t):
			s += 5
		case len(toks) == 1 && subseq(name, t):
			s += 2
		default:
			return 0
		}
	}
	switch {
	case name == joined:
		s += 1000
	case last == joined:
		s += 900
	case strings.HasPrefix(name, joined):
		s += 400
	case strings.HasPrefix(last, joined):
		s += 300
	}
	return s
}

func rank(entries []Entry, q string) []Entry {
	toks := strings.Fields(strings.ToLower(q))
	joined := strings.Join(toks, " ")
	type sc struct {
		e Entry
		s int
	}
	var res []sc
	for _, e := range entries {
		if s := score(strings.ToLower(e.Name), strings.ToLower(e.Type), toks, joined); s > 0 {
			res = append(res, sc{e, s})
		}
	}
	sort.SliceStable(res, func(i, j int) bool {
		if res[i].s != res[j].s {
			return res[i].s > res[j].s
		}
		return len(res[i].e.Name) < len(res[j].e.Name)
	})
	out := make([]Entry, len(res))
	for i, r := range res {
		out[i] = r.e
	}
	return out
}

// ---------- page extraction ----------

func loadPage(slug, path string) (string, error) {
	b, err := cached(filepath.Join(cacheDir(), slug, "db.json"), docURL(slug, "db.json"), 0)
	if err != nil {
		return "", err
	}
	var db map[string]string
	if err := json.Unmarshal(b, &db); err != nil {
		return "", err
	}
	for _, k := range []string{path, strings.TrimSuffix(path, "/"), strings.TrimSuffix(path, "/") + "/index", strings.TrimSuffix(path, ".html")} {
		if h, ok := db[k]; ok {
			return h, nil
		}
	}
	return "", fmt.Errorf("page %q not found in %s", path, slug)
}

func section(md string, ids map[string]int, frag string) string {
	o, ok := ids[frag]
	if !ok {
		if u, err := url.PathUnescape(frag); err == nil {
			o, ok = ids[u]
		}
	}
	if !ok {
		return md
	}
	start := strings.LastIndexByte(md[:o], '\n') + 1
	end := len(md)
	for _, p := range ids {
		if p > o {
			if ls := strings.LastIndexByte(md[:p], '\n') + 1; ls > start && ls < end {
				end = ls
			}
		}
	}
	return strings.TrimSpace(md[start:end])
}

// ---------- output ----------

func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func render(md string, o opts) {
	if o.raw || !isTTY(os.Stdout) {
		fmt.Print(md)
		return
	}
	argv := strings.Fields(os.Getenv("DDOC_RENDERER"))
	if len(argv) == 0 {
		argv = []string{"glow"}
		if o.pager {
			argv = append(argv, "-p")
		}
		argv = append(argv, "-")
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "ddoc: %s not found, printing raw markdown\n", argv[0])
		fmt.Print(md)
		return
	}
	cmd := exec.Command(path, argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(md), os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "ddoc: renderer failed (%v), printing raw markdown\n", err)
		fmt.Print(md)
	}
}

// ---------- commands ----------

func cmdLs(filter string) {
	f := strings.ToLower(filter)
	for _, d := range loadDocs() {
		if f != "" && !strings.Contains(strings.ToLower(d.Slug+" "+d.Name), f) {
			continue
		}
		mark := " "
		if _, err := os.Stat(filepath.Join(cacheDir(), d.Slug, "db.json")); err == nil {
			mark = "*"
		}
		fmt.Printf("%s %-24s %s %s\n", mark, d.Slug, d.Name, d.Version)
	}
}

func cmdUpdate(name string) {
	d, ok := resolve(loadDocs(), name)
	if !ok {
		die("unknown docset %q (try: ddoc ls)", name)
	}
	_ = os.RemoveAll(filepath.Join(cacheDir(), d.Slug))
	for _, f := range []string{"index.json", "db.json"} {
		if _, err := cached(filepath.Join(cacheDir(), d.Slug, f), docURL(d.Slug, f), 0); err != nil {
			die("%v", err)
		}
	}
	fmt.Fprintf(os.Stderr, "ddoc: %s updated\n", d.Slug)
}

func main() {
	var o opts
	var pos []string
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-l":
			o.list = true
		case a == "-f":
			o.full = true
		case a == "-r":
			o.raw = true
		case a == "-p":
			o.pager = true
		case a == "-n" && i+1 < len(args):
			o.n, _ = strconv.Atoi(args[i+1])
			i++
		case a == "-h" || a == "--help":
			fmt.Print(usageText)
			return
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) == 0 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	switch pos[0] {
	case "ls":
		f := ""
		if len(pos) > 1 {
			f = pos[1]
		}
		cmdLs(f)
		return
	case "update":
		if len(pos) < 2 {
			die("usage: ddoc update <docset>")
		}
		cmdUpdate(pos[1])
		return
	}

	docs := loadDocs()
	var doc Doc
	var query string
	first, rest := pos[0], pos[1:]
	if i := strings.Index(first, ":"); i > 0 && !strings.HasPrefix(first[i:], "::") {
		d, ok := resolve(docs, first[:i])
		if !ok {
			die("unknown docset %q (try: ddoc ls)", first[:i])
		}
		doc = d
		query = strings.Join(append([]string{first[i+1:]}, rest...), " ")
	} else if d, ok := resolve(docs, first); ok {
		doc, query = d, strings.Join(rest, " ")
	} else if def := os.Getenv("DDOC_DOCSET"); def != "" {
		d, ok := resolve(docs, def)
		if !ok {
			die("DDOC_DOCSET=%q is not a known docset", def)
		}
		doc, query = d, strings.Join(pos, " ")
	} else {
		die("unknown docset %q (try: ddoc ls)", first)
	}
	if strings.TrimSpace(query) == "" {
		die("no query given")
	}

	b, err := cached(filepath.Join(cacheDir(), doc.Slug, "index.json"), docURL(doc.Slug, "index.json"), 0)
	if err != nil {
		die("%v", err)
	}
	var idx struct {
		Entries []Entry `json:"entries"`
	}
	if err := json.Unmarshal(b, &idx); err != nil {
		die("bad index.json: %v", err)
	}
	hits := rank(idx.Entries, query)
	if len(hits) == 0 {
		die("no match for %q in %s", query, doc.Slug)
	}
	if o.list {
		for i, e := range hits {
			if i >= 30 {
				break
			}
			fmt.Printf("%2d  %-44s %s\n", i+1, e.Name, e.Type)
		}
		return
	}
	pick := 0
	if o.n > 0 {
		pick = o.n - 1
	}
	if pick >= len(hits) {
		die("only %d matches", len(hits))
	}
	e := hits[pick]

	path, frag := e.Path, ""
	if i := strings.IndexByte(path, '#'); i >= 0 {
		path, frag = path[:i], path[i+1:]
	}
	page, err := loadPage(doc.Slug, path)
	if err != nil {
		die("%v", err)
	}
	base := "https://devdocs.io/" + doc.Slug + "/" + path
	md, ids := htmlToMD(page, base)
	if frag != "" && !o.full {
		md = section(md, ids, frag)
	}
	link := "https://devdocs.io/" + doc.Slug + "/" + e.Path
	head := fmt.Sprintf("> **%s** — %s · [devdocs.io](%s)\n\n", e.Name, doc.Name, link)
	render(head+md+"\n", o)

	if pick == 0 && len(hits) > 1 {
		var alt []string
		for _, h := range hits[1:min(len(hits), 6)] {
			alt = append(alt, h.Name)
		}
		fmt.Fprintf(os.Stderr, "ddoc: also: %s  (-l to list, -n N to pick)\n", strings.Join(alt, " | "))
	}
}
// ---------- html -> markdown ----------

func htmlToMD(html string, baseURL string) (string, map[string]int) {
	idMarks := map[string]string{}
	var b strings.Builder
	type listState struct {
		ordered bool
		index   int
	}
	var listStack []listState
	inPre := false
	var preBuf strings.Builder
	preLang := ""
	skip := 0
	var linkHref string
	var linkText strings.Builder
	inLink := false
	var headingLevel int
	var headingText strings.Builder
	inHeading := false
	var pendingNL int
	markN := 0

	markID := func(id string) {
		if id == "" {
			return
		}
		if _, exists := idMarks[id]; exists {
			return
		}
		markN++
		m := fmt.Sprintf("\x00ID%d\x00", markN)
		idMarks[id] = m
		b.WriteString(m)
	}
	flushNL := func() {
		for pendingNL > 0 {
			b.WriteByte('\n')
			pendingNL--
		}
	}
	write := func(s string) {
		if s == "" {
			return
		}
		flushNL()
		b.WriteString(s)
	}
	needNL := func(n int) {
		if n > pendingNL {
			pendingNL = n
		}
	}

	for i := 0; i < len(html); {
		if html[i] == '<' {
			j := strings.IndexByte(html[i:], '>')
			if j < 0 {
				write(html[i:])
				break
			}
			tag := html[i+1 : i+j]
			i = i + j + 1
			raw := strings.TrimSpace(tag)
			if raw == "" {
				continue
			}
			closing := strings.HasPrefix(raw, "/")
			if closing {
				raw = strings.TrimSpace(raw[1:])
			}
			selfClose := strings.HasSuffix(raw, "/")
			if selfClose {
				raw = strings.TrimSpace(raw[:len(raw)-1])
			}
			name := raw
			attrs := ""
			if k := strings.IndexAny(raw, " \t\n\r"); k >= 0 {
				name = raw[:k]
				attrs = raw[k+1:]
			}
			name = strings.ToLower(name)

			if skip > 0 {
				if closing && (name == "script" || name == "style" || name == "noscript") {
					skip--
				} else if !closing && !selfClose && (name == "script" || name == "style" || name == "noscript") {
					skip++
				}
				continue
			}
			if !closing && (name == "script" || name == "style" || name == "noscript") {
				skip = 1
				continue
			}

			getAttr := func(key string) string {
				lower := strings.ToLower(attrs)
				for p := 0; p < len(lower); {
					for p < len(lower) && (lower[p] == ' ' || lower[p] == '\t' || lower[p] == '\n' || lower[p] == '\r') {
						p++
					}
					if p >= len(lower) {
						break
					}
					ks := p
					for p < len(lower) && lower[p] != '=' && lower[p] != ' ' && lower[p] != '\t' && lower[p] != '\n' && lower[p] != '\r' {
						p++
					}
					k := lower[ks:p]
					for p < len(lower) && (lower[p] == ' ' || lower[p] == '\t' || lower[p] == '\n' || lower[p] == '\r') {
						p++
					}
					val := ""
					if p < len(lower) && lower[p] == '=' {
						p++
						for p < len(lower) && (lower[p] == ' ' || lower[p] == '\t' || lower[p] == '\n' || lower[p] == '\r') {
							p++
						}
						if p < len(lower) && (lower[p] == '"' || lower[p] == '\'') {
							q := lower[p]
							p++
							vs := p
							for p < len(lower) && lower[p] != q {
								p++
							}
							val = attrs[vs:p]
							if p < len(lower) {
								p++
							}
						} else {
							vs := p
							for p < len(lower) && lower[p] != ' ' && lower[p] != '\t' && lower[p] != '\n' && lower[p] != '\r' {
								p++
							}
							val = attrs[vs:p]
						}
					}
					if k == key {
						return htmlUnescape(val)
					}
				}
				return ""
			}

			if !closing {
				if id := getAttr("id"); id != "" {
					flushNL()
					markID(id)
				} else if name == "a" {
					if nm := getAttr("name"); nm != "" {
						flushNL()
						markID(nm)
					}
				}
			}

			switch name {
			case "br":
				if inPre {
					write("\n")
				} else {
					write("  \n")
				}
			case "hr":
				needNL(2)
				write("---")
				needNL(2)
			case "p", "div", "section", "article", "header", "footer", "main", "aside", "nav":
				needNL(2)
			case "h1", "h2", "h3", "h4", "h5", "h6":
				level := int(name[1] - '0')
				if !closing {
					needNL(2)
					flushNL()
					inHeading = true
					headingLevel = level
					headingText.Reset()
				} else if inHeading {
					text := strings.TrimSpace(headingText.String())
					flushNL()
					b.WriteString(strings.Repeat("#", headingLevel) + " " + text)
					needNL(2)
					inHeading = false
				}
			case "pre":
				if !closing {
					needNL(2)
					flushNL()
					inPre = true
					preBuf.Reset()
					preLang = langFromClass(getAttr("class"))
					if preLang == "" {
						preLang = normalizeLang(getAttr("data-language"))
					}
					if preLang == "" {
						preLang = normalizeLang(getAttr("data-lang"))
					}
				} else if inPre {
					code := preBuf.String()
					code = strings.ReplaceAll(code, "\r\n", "\n")
					code = strings.TrimPrefix(code, "\n")
					code = strings.TrimSuffix(code, "\n")
					b.WriteString("```")
					if preLang != "" {
						b.WriteString(preLang)
					}
					b.WriteByte('\n')
					b.WriteString(code)
					b.WriteByte('\n')
					b.WriteString("```")
					needNL(2)
					inPre = false
					preLang = ""
					preBuf.Reset()
				}
			case "code":
				if inPre {
					if !closing {
						cls := getAttr("class")
						lang := langFromClass(cls)
						if lang == "" {
							lang = getAttr("data-language")
						}
						if lang == "" {
							lang = getAttr("data-lang")
						}
						if lang != "" && preLang == "" {
							preLang = lang
						}
					}
				} else {
					if !closing {
						write("`")
					} else {
						write("`")
					}
				}
			case "strong", "b":
				write("**")
			case "em", "i":
				write("*")
			case "a":
				if !closing {
					linkHref = getAttr("href")
					linkText.Reset()
					inLink = true
				} else if inLink {
					text := strings.TrimSpace(linkText.String())
					if text == "" {
						text = linkHref
					}
					href := resolveHref(baseURL, linkHref)
					if href == "" {
						write(text)
					} else {
						write("[" + text + "](" + href + ")")
					}
					inLink = false
					linkHref = ""
				}
			case "ul", "ol":
				if !closing {
					listStack = append(listStack, listState{ordered: name == "ol", index: 0})
					needNL(1)
				} else {
					if len(listStack) > 0 {
						listStack = listStack[:len(listStack)-1]
					}
					needNL(2)
				}
			case "li":
				if !closing {
					needNL(1)
					indent := strings.Repeat("  ", max(0, len(listStack)-1))
					bullet := "- "
					if len(listStack) > 0 {
						ls := &listStack[len(listStack)-1]
						if ls.ordered {
							ls.index++
							bullet = fmt.Sprintf("%d. ", ls.index)
						}
					}
					flushNL()
					b.WriteString(indent + bullet)
				} else {
					needNL(1)
				}
			case "blockquote":
				if !closing {
					needNL(2)
					write("> ")
				} else {
					needNL(2)
				}
			case "tr":
				if !closing {
					flushNL()
					b.WriteString("|")
				} else {
					b.WriteString("\n")
				}
			case "th", "td":
				if !closing {
					b.WriteString(" ")
				} else {
					b.WriteString(" |")
				}
			case "table":
				needNL(2)
			}
			continue
		}

		j := strings.IndexByte(html[i:], '<')
		if j < 0 {
			j = len(html) - i
		}
		text := htmlUnescape(html[i : i+j])
		i += j
		if skip > 0 {
			continue
		}
		if inPre {
			preBuf.WriteString(text)
			continue
		}
		text2, lead, trail := collapseWS(text)
		if text2 == "" {
			if lead && !inHeading && !inLink && pendingNL == 0 {
				bs := b.String()
				if len(bs) > 0 {
					last := bs[len(bs)-1]
					if last != ' ' && last != '\n' && last != '(' && last != '[' && last != '>' {
						b.WriteByte(' ')
					}
				}
			}
			continue
		}
		if inHeading {
			if lead && headingText.Len() > 0 {
				headingText.WriteByte(' ')
			}
			headingText.WriteString(text2)
			if trail {
				headingText.WriteByte(' ')
			}
			continue
		}
		if inLink {
			if lead && linkText.Len() > 0 {
				linkText.WriteByte(' ')
			}
			linkText.WriteString(text2)
			if trail {
				linkText.WriteByte(' ')
			}
			continue
		}
		if lead && pendingNL == 0 {
			bs := b.String()
			if len(bs) > 0 {
				last := bs[len(bs)-1]
				if last != ' ' && last != '\n' && last != '(' && last != '[' && last != '>' {
					b.WriteByte(' ')
				}
			}
		}
		write(text2)
		if trail {
			b.WriteByte(' ')
		}
	}

	out2 := strings.TrimSpace(b.String())
	out2 = collapseBlankLines(out2)
	type mp struct {
		id, m string
		pos   int
	}
	var mps []mp
	for id, m := range idMarks {
		p := strings.Index(out2, m)
		if p >= 0 {
			mps = append(mps, mp{id, m, p})
		}
	}
	sort.Slice(mps, func(i, j int) bool { return mps[i].pos < mps[j].pos })
	var outb strings.Builder
	ids := map[string]int{}
	cursor := 0
	for _, it := range mps {
		if it.pos < cursor {
			continue
		}
		outb.WriteString(out2[cursor:it.pos])
		ids[it.id] = outb.Len()
		cursor = it.pos + len(it.m)
	}
	outb.WriteString(out2[cursor:])
	out := strings.TrimSpace(outb.String()) + "\n"
	for k, v := range ids {
		if v > len(out) {
			ids[k] = len(out)
		}
	}
	return out, ids
}

func resolveHref(baseURL, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	l := strings.ToLower(href)
	if strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "mailto:") || strings.HasPrefix(l, "data:") {
		return href
	}
	if baseURL == "" {
		return href
	}
	b, err := url.Parse(baseURL)
	if err != nil {
		return href
	}
	r, err := url.Parse(href)
	if err != nil {
		return href
	}
	return b.ResolveReference(r).String()
}

func langFromClass(class string) string {
	class = strings.TrimSpace(class)
	if class == "" {
		return ""
	}
	parts := strings.Fields(class)
	// prefer explicit language- / lang- prefixes
	for _, p := range parts {
		lp := strings.ToLower(p)
		for _, pref := range []string{"language-", "lang-", "highlight-source-"} {
			if strings.HasPrefix(lp, pref) {
				return normalizeLang(strings.TrimPrefix(lp, pref))
			}
		}
	}
	// common bare class names used by highlighters
	for _, p := range parts {
		lp := strings.ToLower(p)
		switch lp {
		case "nim", "rust", "go", "python", "javascript", "typescript", "c", "cpp", "java", "ruby", "bash", "sh", "json", "yaml", "toml", "sql", "html", "css":
			return normalizeLang(lp)
		}
	}
	return ""
}

func normalizeLang(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(s, "language-")
	s = strings.TrimPrefix(s, "lang-")
	switch s {
	case "js":
		return "javascript"
	case "ts":
		return "typescript"
	case "py":
		return "python"
	case "rs":
		return "rust"
	case "golang":
		return "go"
	case "sh", "shell", "console":
		return "bash"
	case "c++":
		return "cpp"
	case "yml":
		return "yaml"
	case "nimrod":
		return "nim"
	}
	// keep only simple tokens
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '+' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func htmlUnescape(s string) string {
	r := strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", "\"",
		"&#39;", "'",
		"&nbsp;", " ",
		"&#x27;", "'",
		"&#x2F;", "/",
		"&mdash;", "-",
		"&ndash;", "-",
	)
	s = r.Replace(s)
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '&' && i+2 < len(s) && s[i+1] == '#' {
			j := i + 2
			hex := false
			if j < len(s) && (s[j] == 'x' || s[j] == 'X') {
				hex = true
				j++
			}
			k := j
			for k < len(s) && ((s[k] >= '0' && s[k] <= '9') || (hex && ((s[k] >= 'a' && s[k] <= 'f') || (s[k] >= 'A' && s[k] <= 'F')))) {
				k++
			}
			if k > j && k < len(s) && s[k] == ';' {
				n := 0
				if hex {
					for p := j; p < k; p++ {
						c := s[p]
						switch {
						case c >= '0' && c <= '9':
							n = n*16 + int(c-'0')
						case c >= 'a' && c <= 'f':
							n = n*16 + 10 + int(c-'a')
						case c >= 'A' && c <= 'F':
							n = n*16 + 10 + int(c-'A')
						}
					}
				} else {
					for p := j; p < k; p++ {
						n = n*10 + int(s[p]-'0')
					}
				}
				if n > 0 && n <= 0x10FFFF {
					b.WriteRune(rune(n))
					i = k + 1
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func collapseWS(s string) (string, bool, bool) {
	var b strings.Builder
	space := false
	lead := false
	first := true
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if first {
				lead = true
			}
			space = true
			continue
		}
		if space && !first {
			b.WriteByte(' ')
		}
		space = false
		first = false
		b.WriteRune(r)
	}
	return b.String(), lead, space
}

func collapseBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	blank := 0
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			blank++
			if blank <= 1 {
				out = append(out, "")
			}
			continue
		}
		blank = 0
		out = append(out, strings.TrimRight(ln, " \t"))
	}
	return strings.Join(out, "\n")
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
