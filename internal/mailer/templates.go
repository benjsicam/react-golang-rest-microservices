package mailer

import (
	"bytes"
	"embed"
	"fmt"
	htmltemplate "html/template"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	texttemplate "text/template"
)

// FieldType is the kind of value a template's field takes.
type FieldType int

const (
	// Text is a non-blank string.
	Text FieldType = iota
	// URL is an http(s) URL: a javascript: or data: URL in an email is an attack.
	URL
	// Minutes is a positive whole number.
	Minutes
	// List is a non-empty list of non-blank strings.
	List
)

// Template is a mail the service sends.
type Template struct {
	Subject string
	// Fields are every field the template reads, all required. Nothing else reaches the template.
	Fields map[string]FieldType
}

// Templates are the mails the service sends, by name (the files in templates/). Only these can be sent: the name is
// never used as a path otherwise.
var Templates = map[string]Template{
	"welcome":                {Subject: "Welcome to REST Blog", Fields: map[string]FieldType{"name": Text}},
	"password-changed":       {Subject: "Your password was changed", Fields: map[string]FieldType{"name": Text}},
	"password-reset":         {Subject: "Reset your password", Fields: map[string]FieldType{"name": Text, "resetUrl": URL, "expiresInMinutes": Minutes}},
	"email-changed":          {Subject: "Your email address was changed", Fields: map[string]FieldType{"name": Text}},
	"email-changed-previous": {Subject: "Your email address was changed", Fields: map[string]FieldType{"name": Text}},
	"profile-updated":        {Subject: "Your profile was updated", Fields: map[string]FieldType{"name": Text, "changes": List}},
	"new-comment":            {Subject: "New comment on your post", Fields: map[string]FieldType{"postAuthor": Text, "commentAuthor": Text, "comment": Text, "post": Text}},
}

//go:embed templates
var files embed.FS

var functions = map[string]any{"join": join, "line": line, "quote": quote}

func join(values []any, separator string) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i], _ = value.(string)
	}

	return strings.Join(parts, separator)
}

// line is a value on one line of plain text: a line break in a name or a title would otherwise start a paragraph of its
// own, which would read as the mail's own words.
func line(value any) string {
	return strings.Join(strings.Fields(strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(fmt.Sprint(value))), " ")
}

// quote is text quoted on every line, as mail clients quote, so that no line of it reads as the mail's own words.
func quote(value any) string {
	lines := strings.Split(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(fmt.Sprint(value)), "\n")
	for i, text := range lines {
		lines[i] = strings.TrimRight("> "+text, " ")
	}

	return strings.Join(lines, "\n")
}

// Rendered is a mail, ready to send.
type Rendered struct {
	Subject string
	HTML    string
	Text    string
}

// Renderer renders the templates: HTML with every value escaped (html/template), so that names and comments typed by
// users cannot inject markup, and a plain text alternative.
type Renderer struct {
	html map[string]*htmltemplate.Template
	text map[string]*texttemplate.Template
}

// NewRenderer parses every template, once.
func NewRenderer() (*Renderer, error) {
	renderer := &Renderer{html: map[string]*htmltemplate.Template{}, text: map[string]*texttemplate.Template{}}

	for name := range Templates {
		html, err := htmltemplate.New(name).Funcs(functions).ParseFS(files, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, err
		}

		text, err := texttemplate.New(name+".txt").Funcs(functions).ParseFS(files, "templates/"+name+".txt")
		if err != nil {
			return nil, err
		}

		renderer.html[name] = html
		renderer.text[name] = text
	}

	return renderer, nil
}

// Render renders a template with its context.
func (r *Renderer) Render(name string, context map[string]any) (Rendered, error) {
	definition := Templates[name]
	context["subject"] = definition.Subject

	var html, text bytes.Buffer

	if err := r.html[name].ExecuteTemplate(&html, "layout", context); err != nil {
		return Rendered{}, err
	}

	if err := r.text[name].Execute(&text, context); err != nil {
		return Rendered{}, err
	}

	return Rendered{Subject: definition.Subject, HTML: html.String(), Text: text.String()}, nil
}

func isText(value any) bool {
	text, ok := value.(string)

	return ok && strings.TrimSpace(text) != ""
}

func isURL(value any) bool {
	if !isText(value) {
		return false
	}

	parsed, err := url.Parse(value.(string))

	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != ""
}

func isMinutes(value any) bool {
	number, ok := value.(float64)

	return ok && number > 0 && number == math.Trunc(number) && number <= math.MaxInt32
}

func isList(value any) bool {
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		return false
	}

	for _, item := range list {
		if !isText(item) {
			return false
		}
	}

	return true
}

var validators = map[FieldType]func(any) bool{Text: isText, URL: isURL, Minutes: isMinutes, List: isList}

// Context is the context of a template: its fields, taken from the data, or the name of the first field that is
// missing or invalid. Fields the template does not declare are dropped.
func Context(definition Template, data map[string]any) (map[string]any, string) {
	context := make(map[string]any, len(definition.Fields)+1)

	names := make([]string, 0, len(definition.Fields))
	for name := range definition.Fields {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		value := data[name]
		if !validators[definition.Fields[name]](value) {
			return nil, name
		}

		if definition.Fields[name] == Minutes {
			value = int64(value.(float64))
		}

		context[name] = value
	}

	return context, ""
}

// singleAddress is one plain address: a list (commas, semicolons), a display name or a line break would let the
// caller send the mail to more people, or add headers.
var singleAddress = regexp.MustCompile(`^[^\s@,;:<>()\[\]\\"]+@[^\s@,;:<>()\[\]\\"]+\.[^\s@,;:<>()\[\]\\"]+$`)

// IsSingleAddress is whether a recipient is one plain address.
func IsSingleAddress(to string) bool {
	return len(to) <= 254 && singleAddress.MatchString(to)
}
