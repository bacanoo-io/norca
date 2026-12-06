// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package runref holds the references a module makes to values that only
// exist on a node at run time (design 4.2): an environment variable of the
// task, a node attribute, an item of a secret or of a Variable, the
// addresses of a service.
//
// How such a reference is written depends on where its value lands. In an
// attribute of a job the client interpolates ${NORCA_ALLOC_DIR}; in the data
// of a task template the template reads {{ env "NORCA_ALLOC_DIR" }}; inside a
// string of an encoded configuration the value must also be escaped for that
// configuration. The engine does not know where a value lands: the job
// decoder of the host does, and an encoder knows how it quotes. So the
// functions of a module return a placeholder, a Part written into the text,
// and whoever knows the place resolves it with Replace.
package runref

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The delimiters of a placeholder: two characters of the private use area of
// Unicode, which no configuration writes.
const (
	delimOpen  = '\uE000'
	delimClose = '\uE001'
)

// Kind is what a part refers to.
type Kind string

// The kinds of parts.
const (
	// KindEnv is an environment variable of the task or a node attribute:
	// runtime_env(), runtime(), and a runtime reference written in a job.
	KindEnv Kind = "env"
	// KindSecret is an item of a secret of the built-in secret store.
	KindSecret Kind = "secret"
	// KindVariable is an item of a Norca Variable.
	KindVariable Kind = "variable"
	// KindService is one address of a service of the native catalog.
	KindService Kind = "service"
	// KindServices is the list of the addresses of a service.
	KindServices Kind = "services"
)

// Quote is how the value of a part is quoted where it lands.
type Quote string

// The quotes of a part.
const (
	// QuoteAuto lets the place decide: none in a task template, the
	// quoting of the configuration in an encoder.
	QuoteAuto Quote = ""
	// QuoteNone inserts the value as it is.
	QuoteNone Quote = "none"
	// QuoteConf is a double-quoted string of a configuration such as that
	// of NATS, with \, ", the line breaks and the tab escaped.
	QuoteConf Quote = "conf"
	// QuoteConfEscape escapes as QuoteConf does, without the quotes: a
	// value inside a double-quoted string.
	QuoteConfEscape Quote = "conf-escape"
	// QuoteSQL is a single-quoted string of SQL, with ' doubled.
	QuoteSQL Quote = "sql"
	// QuoteJSON is a string of JSON, which YAML and TOML read too: in
	// double quotes, with every character escaped that JSON escapes.
	QuoteJSON Quote = "json"
	// QuoteJSONEscape escapes as QuoteJSON does, without the quotes: a
	// value inside a string of JSON, YAML or TOML.
	QuoteJSONEscape Quote = "json-escape"
)

// Part is a reference to a value of run time.
type Part struct {
	Kind Kind `json:"k"`
	// Name is the variable or attribute of KindEnv, the path of a secret or
	// a Variable, the name of a service.
	Name string `json:"n"`
	// Item is the item of a secret or a Variable.
	Item  string `json:"i,omitempty"`
	Quote Quote  `json:"q,omitempty"`
	// Trim trims the white space around the value of a secret or a Variable.
	Trim bool `json:"t,omitempty"`
	// Scheme is written before each address of a service: scheme://.
	Scheme string `json:"s,omitempty"`
	// NoPort leaves the port out of the address of a service.
	NoPort bool `json:"p,omitempty"`
	// ExcludeSelf leaves the own allocation out of the addresses.
	ExcludeSelf bool `json:"x,omitempty"`
	// Lead is written before the first address, Sep between two. Sep has
	// two meanings, which Joined tells apart:
	//   - Joined unset: the addresses are the items of a list. An encoder
	//     that writes them into a list of its configuration sets Lead and
	//     Sep (", " after the known items of the list), and quotes each
	//     address by Quote.
	//   - Joined set: join() made the addresses one string, with Sep, its
	//     separator, between two; Lead is empty. The string is one value:
	//     quoted as a whole by Quote, with Sep escaped for the quotes, and
	//     an encoder takes it for a string, not for the items of a list.
	// Without Sep the addresses are separated by commas.
	Lead string `json:"l,omitempty"`
	Sep  string `json:"e,omitempty"`
	// Joined says that join() made the addresses of KindServices one
	// string (see Sep).
	Joined bool `json:"j,omitempty"`
	// Placed says that an encoder wrote the part into its configuration.
	Placed bool `json:"w,omitempty"`
	// Outer are the escapes of the encoders that wrote, as a string of
	// their own, a configuration the part is in: innermost first, each
	// QuoteJSONEscape or QuoteConfEscape. What the part becomes is escaped
	// by each, and so are the quotes around it.
	Outer []Quote `json:"o,omitempty"`
	// Min, Datacenters, Namespace, Tag and Timeout are the options of the
	// lookup of a service (service-lookups 6): the client waits before the
	// task starts until Min instances of the service are healthy, in
	// Datacenters (all of the region when empty), of Namespace (the job's
	// when empty), with Tag, for at most Timeout (a duration of Go, such as
	// "5m"). In a task template they make the gate of the task (Gate), and
	// Datacenters and Tag filter the instances the template lists
	// (ResolveIn); a Namespace other than the job's is refused there. Zero
	// values are the defaults of the lookup.
	Min         int      `json:"m,omitempty"`
	Datacenters []string `json:"d,omitempty"`
	Namespace   string   `json:"ns,omitempty"`
	Tag         string   `json:"g,omitempty"`
	Timeout     string   `json:"to,omitempty"`
	// RefNamespace says that Namespace is that of a service reference, not
	// an option of the call: the error of a template names the reference.
	RefNamespace bool `json:"rn,omitempty"`
	// Region is the region of a service reference. The engine does not
	// check it: the job decoder refuses a lookup whose Region is set and
	// is not the region of the job, as a lookup stays in its region.
	Region string `json:"r,omitempty"`
	// FromRef says that the part names the service of a service_ref.
	FromRef bool `json:"fr,omitempty"`
	// NoWait says that the call gave wait = false: the lookup does not wait
	// for the instances.
	NoWait bool `json:"nw,omitempty"`
	// Wait says that the call gave wait = true: in a task template a plain
	// name gates the task as a service_ref does (Gate). A job attribute
	// always waits.
	Wait bool `json:"wt,omitempty"`
}

// LookupSpec is the lookup of a service a part stands for in a job
// attribute: what the job decoder of the host writes as a service_lookup
// block of the task. A zero value is the default of the lookup.
type LookupSpec struct {
	Service, Namespace, Region, Tag, Timeout, Scheme, Separator string
	Datacenters                                                 []string
	Min                                                         int
	ExcludeSelf, NoPort                                         bool
}

// LookupSpec returns the lookup of a part of KindService or KindServices.
// Separator is that of join() when Joined, escaped for the quotes the part
// lands in (its Quote, then each Outer), as a task template escapes it: the
// client writes it as it is between two addresses, into text an encoder
// may have quoted. Without Joined it is empty, the default of the lookup:
// the separator of the list of an encoder is not one of the lookup. Region
// is that of a service reference, which the decoder compares with the
// job's.
func (p Part) LookupSpec() LookupSpec {
	var sep string
	if p.Joined {
		sep = p.outerText(p.quoteText(p.Sep))
	}

	return LookupSpec{
		Service: p.Name, Namespace: p.Namespace, Region: p.Region, Tag: p.Tag, Timeout: p.Timeout, Scheme: p.Scheme,
		Separator: sep, Datacenters: slices.Clone(p.Datacenters), Min: p.Min,
		ExcludeSelf: p.ExcludeSelf, NoPort: p.NoPort,
	}
}

// Gate returns the lookup a task template the part lands in waits for, the
// gate of the task (design service-lookups 15), and whether there is one:
// for a part of KindService or KindServices without NoWait, always for a
// service_ref (FromRef), else only with Wait (the call gave wait = true),
// Min or Timeout: Datacenters and Tag of a plain name only filter the list
// of the template. A plain name is often the own cluster service of the
// module, whose members would each wait for another one. The
// gate reads no address: its spec is LookupSpec without Scheme, Separator
// and NoPort, so that equal options share one lookup of the task.
func (p Part) Gate() (LookupSpec, bool) {
	if (p.Kind != KindService && p.Kind != KindServices) || p.NoWait {
		return LookupSpec{}, false
	}

	// Of a plain name only what asks for a wait gates: datacenters and a tag
	// alone filter the list of the template.
	waits := p.Wait || p.Min != 0 || p.Timeout != ""
	if !p.FromRef && !waits {
		return LookupSpec{}, false
	}

	spec := p.LookupSpec()
	spec.Scheme, spec.Separator, spec.NoPort = "", "", false

	return spec, true
}

// LookupRef returns what a part of KindService or KindServices becomes in
// a job attribute, given the label of its lookup: the reference the client
// interpolates, ${service.<label>.address} or ${service.<label>.addresses},
// in the quotes of Quote and escaped by each Outer, as runtime_env() is
// there (Resolve).
func (p Part) LookupRef(label string) string {
	attr := "address"
	if p.Kind == KindServices {
		attr = "addresses"
	}

	return p.quoted("${service."+label+"."+attr+"}", false)
}

// String returns the placeholder of the part.
func (p Part) String() string {
	data, err := json.Marshal(p)
	if err != nil {
		// A Part holds strings, bools, an int and slices of strings only.
		panic(err)
	}

	return string(delimOpen) + base64.RawURLEncoding.EncodeToString(data) + string(delimClose)
}

// Contains reports whether s holds a placeholder.
func Contains(s string) bool {
	return strings.ContainsRune(s, delimOpen)
}

// ContainsDelimiter reports whether s holds a character of the delimiters
// of a placeholder, whole or not.
func ContainsDelimiter(s string) bool {
	return strings.ContainsRune(s, delimOpen) || strings.ContainsRune(s, delimClose)
}

// ErrDelimiter is the error of a text from outside the module that holds a
// character of the delimiters: it could forge a placeholder, which the
// host would write as a lookup the module never wrote.
var ErrDelimiter = errors.New("it holds U+E000 or U+E001, characters Rigger keeps for the references of run time")

// ErrInvalid is the error of a malformed placeholder.
var ErrInvalid = errors.New("invalid runtime reference")

// Segment is a piece of a text: literal text, or a part.
type Segment struct {
	Text string
	Part *Part
}

// Split splits s into its literal text and its parts.
func Split(s string) ([]Segment, error) {
	var out []Segment

	for s != "" {
		i := strings.IndexRune(s, delimOpen)
		if i < 0 {
			out = append(out, Segment{Text: s})

			break
		}

		if i > 0 {
			out = append(out, Segment{Text: s[:i]})
		}

		s = s[i+len(string(delimOpen)):]

		j := strings.IndexRune(s, delimClose)
		if j < 0 {
			return nil, ErrInvalid
		}

		data, err := base64.RawURLEncoding.DecodeString(s[:j])
		if err != nil {
			return nil, ErrInvalid
		}

		var p Part
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, ErrInvalid
		}

		out = append(out, Segment{Part: &p})
		s = s[j+len(string(delimClose)):]
	}

	return out, nil
}

// Replace replaces every part of s with what fn returns for it.
func Replace(s string, fn func(Part) (string, error)) (string, error) {
	if !Contains(s) {
		return s, nil
	}

	segs, err := Split(s)
	if err != nil {
		return "", err
	}

	var b strings.Builder

	for _, seg := range segs {
		if seg.Part == nil {
			b.WriteString(seg.Text)

			continue
		}

		text, err := fn(*seg.Part)
		if err != nil {
			return "", err
		}

		b.WriteString(text)
	}

	return b.String(), nil
}

// Place is where a value lands.
type Place int

// The places of a value.
const (
	// PlaceJob is an attribute of a job, which the client interpolates, and
	// every other value outside the data of a task template.
	PlaceJob Place = iota
	// PlaceTemplate is the data of a task template.
	PlaceTemplate
)

// Delims are the delimiters of the actions of a task template. An empty one
// is that of Norca when a template names none: {{ or }}.
type Delims struct {
	Left, Right string
}

// text returns s as text of a template between its actions: an action that
// writes s when s holds the left delimiter, which would begin an action.
func (d Delims) text(s string) string {
	left := d.Left
	if left == "" {
		left = "{{"
	}

	if !strings.Contains(s, left) {
		return s
	}

	return d.acts(strconv.Quote(s))
}

// acts writes actions of a template, one after the other.
func (d Delims) acts(actions ...string) string {
	left, right := d.Left, d.Right
	if left == "" {
		left = "{{"
	}

	if right == "" {
		right = "}}"
	}

	var b strings.Builder
	for _, a := range actions {
		b.WriteString(left + " " + a + " " + right)
	}

	return b.String()
}

// Resolve returns the text of the part where it lands, in the quotes of its
// Quote: an encoder that found the part to be the whole value of a string
// wrote no quotes of its own and set QuoteConf, for every kind and in both
// places. In a task template the actions have the delimiters {{ and }};
// ResolveIn takes those of the template.
//
// Outside a task template the client writes the value in place of ${...}
// and has nothing to escape it with. So there the value is quoted, never
// escaped: one with a \ or a quote of its own is not what the configuration
// it lands in reads.
func (p Part) Resolve(place Place) (string, error) {
	return p.ResolveIn(place, Delims{})
}

// ResolveIn is Resolve with the delimiters of the task template the part
// lands in (left_delimiter and right_delimiter of a template block).
func (p Part) ResolveIn(place Place, d Delims) (string, error) {
	if place == PlaceJob {
		if p.Kind != KindEnv {
			return "", fmt.Errorf("%s: %w", p.Function(), ErrTemplateOnly)
		}

		return p.quoted("${"+p.Name+"}", false), nil
	}

	if err := p.templateLookup(); err != nil {
		return "", err
	}

	switch p.Kind {
	case KindEnv:
		return p.quoted(d.acts("env "+strconv.Quote(p.Name)+p.filters()), true), nil
	case KindSecret:
		// The item is looked up by its key: an item that is there and empty
		// renders empty, one that is not there fails. norcaSecret gives a
		// map of strings, which index reads as "" for both.
		fail := d.acts("sprig_fail " + strconv.Quote(fmt.Sprintf("the secret %s has no item %s", p.Name, p.Item)))

		return p.quoted(d.acts("with norcaSecret "+strconv.Quote(p.Name), "$found := false", "range $key, $value := .",
			"if eq $key "+strconv.Quote(p.Item), "$found = true", "$value"+p.filters(), "end", "end", "if not $found")+
			fail+d.acts("end", "else")+fail+d.acts("end"), true), nil
	case KindVariable:
		// index gives an empty item for a key that is not there, which with
		// takes as true; the key of an item that is there is never empty.
		// A Variable that is not there has no else: the client renders the
		// template once before it has read the Variable, with nomadVar
		// giving nil, and a failure there would end the task; it then waits
		// until the Variable is there.
		return p.quoted(d.acts("with nomadVar "+strconv.Quote(p.Name), "with index . "+strconv.Quote(p.Item), "if .Key",
			".Value"+p.filters(), "else",
			"sprig_fail "+strconv.Quote(fmt.Sprintf("the Variable %s has no item %s", p.Name, p.Item)),
			"end", "end", "end"), true), nil
	case KindService:
		return p.quoted(p.service(d), false), nil
	case KindServices:
		return p.services(d), nil
	default:
		return "", fmt.Errorf("%w: kind %q", ErrInvalid, p.Kind)
	}
}

// ErrTemplateOnly is the error of a part that only a task template can
// resolve, found elsewhere.
var ErrTemplateOnly = errors.New("can be used only in the data of a task template")

// InNamespace returns p in a job of the namespace ns, for a task template:
// a lookup of ns names no namespace, as nomadService looks in that of the
// job.
func (p Part) InNamespace(ns string) Part {
	if p.Namespace != "" && p.Namespace == ns {
		p.Namespace, p.RefNamespace = "", false
	}

	return p
}

// ErrJobOnly is the error of a lookup of a service in a task template that
// names a namespace other than the job's, which only a job attribute can
// look in: the other options of a lookup are the gate of the task there.
var ErrJobOnly = errors.New("for a job attribute (env, args, config), not a task template")

// templateLookup refuses a namespace of a lookup in a task template: its
// nomadService looks in the namespace of the job only (service-lookups 6),
// and the placer of the template clears a namespace that is the job's
// (InNamespace). The other options are the gate of the task (Gate) and the
// filters of the template.
func (p Part) templateLookup() error {
	switch {
	case p.Namespace != "" && p.RefNamespace:
		return fmt.Errorf("%s(): the service_ref names namespace %q; a namespace other than the job's is %w",
			p.Function(), p.Namespace, ErrJobOnly)
	case p.Namespace != "":
		return fmt.Errorf("%s(): a namespace other than the job's is %w", p.Function(), ErrJobOnly)
	}

	return nil
}

// Describe returns the part as a module writes it, for a message:
// runtime_env("NORCA_ALLOC_DIR"), secret_ref("app/db", "password"). A name
// with a dot is a node attribute, which runtime() names.
func (p Part) Describe() string {
	switch p.Kind {
	case KindEnv:
		if strings.Contains(p.Name, ".") {
			return "runtime(" + strconv.Quote(p.Name) + ")"
		}
	case KindSecret, KindVariable:
		return p.Function() + "(" + strconv.Quote(p.Name) + ", " + strconv.Quote(p.Item) + ")"
	case KindService, KindServices:
	}

	return p.Function() + "(" + strconv.Quote(p.Name) + ")"
}

// Function names the function of the module that writes the part, for a
// message: service_addresses for KindServices.
func (p Part) Function() string {
	switch p.Kind {
	case KindEnv:
		return "runtime_env"
	case KindSecret:
		return "secret_ref"
	case KindVariable:
		return "variable_ref"
	case KindService:
		return "service_address"
	case KindServices:
		return "service_addresses"
	default:
		return string(p.Kind)
	}
}

// The escapes of a value in the pipeline of a template: \ first, so that
// the others are not escaped again. A string literal of a template reads
// the escapes of Go.
const (
	confFilters = ` | replaceAll "\\" "\\\\" | replaceAll "\"" "\\\"" | replaceAll "\n" "\\n"` +
		` | replaceAll "\r" "\\r" | replaceAll "\t" "\\t"`
)

// JSONCodeFilters are the filters of a template that escape by its code
// each character toJSON writes as it is and a reader of YAML or TOML, which
// read a string of JSON, does not take: DEL (TOML refuses it), the C1
// controls (YAML refuses them and reads NEL as a line break), the byte
// order mark, U+FFFE and U+FFFF; the encoders escape their own text the
// same way (review of fix/rigger-review-2026-12-01, A9). JSON reads the
// escapes too. toJSON escapes the other controls and the line and
// paragraph separators itself.
var JSONCodeFilters = func() string {
	var b strings.Builder

	codes := []rune{0xfeff, 0xfffe, 0xffff}
	for r := rune(0x9f); r >= 0x7f; r-- {
		codes = append([]rune{r}, codes...)
	}

	for _, r := range codes {
		fmt.Fprintf(&b, ` | replaceAll "%s" "%s"`, escapeOf(r), `\`+escapeOf(r))
	}

	return b.String()
}()

// escapeOf is the escape of r by its code in a string literal of Go and of
// JSON: a backslash, u and four hex digits.
func escapeOf(r rune) string {
	return fmt.Sprintf(`\%c%04x`, 'u', r)
}

// The escapes of a value of JSON in the pipeline of a template: a string
// of JSON, or its text between the quotes.
var (
	jsonFilters       = ` | toJSON` + JSONCodeFilters
	jsonEscapeFilters = ` | toJSON` + JSONCodeFilters + ` | trimPrefix "\"" | trimSuffix "\""`
)

// filters returns the template pipeline that trims and escapes the value,
// for its Quote and then for each of its Outer.
func (p Part) filters() string {
	var f strings.Builder
	if p.Trim {
		f.WriteString(" | trimSpace")
	}

	switch p.Quote {
	case QuoteConf, QuoteConfEscape:
		f.WriteString(confFilters)
	case QuoteJSON:
		f.WriteString(jsonFilters)
	case QuoteJSONEscape:
		f.WriteString(jsonEscapeFilters)
	case QuoteSQL:
		f.WriteString(` | replaceAll "'" "''"`)
	case QuoteAuto, QuoteNone:
	}

	for _, o := range p.Outer {
		switch o {
		case QuoteJSON, QuoteJSONEscape:
			f.WriteString(jsonEscapeFilters)
		case QuoteConf, QuoteConfEscape:
			f.WriteString(confFilters)
		case QuoteAuto, QuoteNone, QuoteSQL:
		}
	}

	return f.String()
}

// confText escapes text written around a value for QuoteConfEscape.
var confText = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)

// outerText escapes text the part writes around its value, such as its
// quotes, for each of its Outer, as filters escapes the value.
func (p Part) outerText(s string) string {
	for _, o := range p.Outer {
		switch o {
		case QuoteJSON, QuoteJSONEscape:
			data, err := json.Marshal(s)
			if err != nil {
				// A string always marshals.
				panic(err)
			}

			s = string(data[1 : len(data)-1])
		case QuoteConf, QuoteConfEscape:
			s = confText.Replace(s)
		case QuoteAuto, QuoteNone, QuoteSQL:
		}
	}

	return s
}

// quoted puts the quotes of p.Quote around a template action, or around
// the ${...} of the client. toJSON writes the quotes of QuoteJSON itself, in
// the pipeline of a value; an action that has none (the addresses of a
// service) and the ${...} of the client get them here.
func (p Part) quoted(action string, pipeline bool) string {
	var q string

	switch p.Quote {
	case QuoteConf:
		q = `"`
	case QuoteJSON:
		if !pipeline {
			q = `"`
		}
	case QuoteSQL:
		q = `'`
	case QuoteAuto, QuoteNone, QuoteConfEscape, QuoteJSONEscape:
	}

	q = p.outerText(q)

	return q + action + q
}

// address is the address of a service registration, the dot of a template.
func (p Part) address(d Delims) string {
	a := p.Scheme
	if a != "" {
		a = p.outerText(a + "://")
	}

	a += d.acts(".Address")
	if !p.NoPort {
		a += ":" + d.acts(".Port")
	}

	return a
}

// conditions are the conditions of the range of nomadService that keep the
// instances the lookup of the part reads: not of the own allocation (only
// with ExcludeSelf), in Datacenters, with Tag. The gate of the task counts
// the same instances, healthy ones only.
func (p Part) conditions() []string {
	var conds []string

	if p.ExcludeSelf {
		conds = append(conds, `if ne .AllocID (env "NORCA_ALLOC_ID")`)
	}

	if len(p.Datacenters) > 0 {
		conds = append(conds, "if regexMatch "+strconv.Quote(datacentersRegexp(p.Datacenters))+" .Datacenter")
	}

	if p.Tag != "" {
		conds = append(conds, "if .Tags | contains "+strconv.Quote(p.Tag))
	}

	return conds
}

// datacentersRegexp returns the regular expression of a datacenter that
// matches one of patterns, where * is any text, as the lookup matches them
// (go-glob); the rest of a pattern is literal.
func datacentersRegexp(patterns []string) string {
	alts := make([]string, 0, len(patterns))

	for _, pattern := range patterns {
		pieces := strings.Split(pattern, "*")
		for i, piece := range pieces {
			pieces[i] = regexp.QuoteMeta(piece)
		}

		alts = append(alts, strings.Join(pieces, ".*"))
	}

	return "^(?:" + strings.Join(alts, "|") + ")$"
}

// service is the address of a service: of the first instance, or, with
// conditions, of the first instance that meets them. Any condition takes
// the guarded range, ExcludeSelf too: service_address() has no exclude_self
// in a module, and a part with it is written correctly all the same.
func (p Part) service(d Delims) string {
	conds := p.conditions()
	if len(conds) == 0 {
		return d.acts("with nomadService "+strconv.Quote(p.Name), "with index . 0") + p.address(d) + d.acts("end", "end")
	}

	var b strings.Builder

	b.WriteString(d.acts("$first := true", "range nomadService "+strconv.Quote(p.Name)))
	b.WriteString(d.acts(conds...))
	b.WriteString(d.acts("if $first", "$first = false") + p.address(d) + d.acts("end"))
	b.WriteString(strings.Repeat(d.acts("end"), len(conds)+1))

	return b.String()
}

// services is the list of the addresses of a service, of the instances
// that meet the conditions: Lead before the first, Sep (a comma by default)
// between two, each double-quoted with QuoteConf, as the items of a list of
// an encoded configuration. Joined, the addresses are one string: quoted as
// a whole, with Sep escaped for the quotes.
func (p Part) services(d Delims) string {
	sep, prefix, suffix := ",", "", ""
	if p.Sep != "" {
		sep = p.Sep
	}

	switch {
	case p.Joined:
		sep = p.quoteText(sep)
	case p.Quote == QuoteConf || p.Quote == QuoteJSON:
		prefix, suffix = p.outerText(`"`), p.outerText(`"`)
	}

	lead, sep := d.text(p.outerText(p.Lead)), d.text(p.outerText(sep))

	var b strings.Builder

	conds := p.conditions()

	b.WriteString(d.acts("$first := true", "range nomadService "+strconv.Quote(p.Name)))
	b.WriteString(d.acts(conds...))
	b.WriteString(d.acts("if $first") + lead + d.acts("else") + sep + d.acts("end", "$first = false"))
	b.WriteString(prefix + p.address(d) + suffix)
	b.WriteString(strings.Repeat(d.acts("end"), len(conds)+1))

	if p.Joined {
		return p.quoted(b.String(), false)
	}

	return b.String()
}

// quoteText escapes text the part writes inside its quotes, such as the
// separator of joined addresses, as filters escapes a value for its Quote.
func (p Part) quoteText(s string) string {
	switch p.Quote {
	case QuoteConf, QuoteConfEscape:
		return confText.Replace(s)
	case QuoteJSON, QuoteJSONEscape:
		data, err := json.Marshal(s)
		if err != nil {
			// A string always marshals.
			panic(err)
		}

		return jsonCodes(string(data[1 : len(data)-1]))
	case QuoteSQL:
		return strings.ReplaceAll(s, "'", "''")
	case QuoteAuto, QuoteNone:
	}

	return s
}

// jsonCodes escapes by its code each character of s that JSONCodeFilters
// escapes in a value.
func jsonCodes(s string) string {
	var b strings.Builder

	for _, r := range s {
		if (r >= 0x7f && r <= 0x9f) || r == 0xfeff || r == 0xfffe || r == 0xffff {
			b.WriteString(escapeOf(r))

			continue
		}

		b.WriteRune(r)
	}

	return b.String()
}
