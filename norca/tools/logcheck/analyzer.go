// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package logcheck is an analyzer of the hclog calls of the norca module: it
// reports what breaks the log convention of the agent (convention.go).
//
// For a call of Trace, Debug, Info, Warn, Error or Log on an hclog.Logger it
// reports a message that is not a constant (a message built with
// fmt.Sprintf, concatenated or taken from a variable), a message that starts
// with a capital letter followed by a lower case one, ends with a period or
// holds a format verb; for those calls and for With it reports an odd number
// of key/value arguments, a key logged twice, a key that is not a constant,
// not lower snake_case, replaced by a key of the convention, ambiguous or
// reserved,
// an error logged under another key than error (or a key ending in _error),
// an object of the structs package, or a list of them, logged as a whole where
// its ID is meant, and a secret field logged as a value or as a part of it.
//
// A call through a variable that holds such a method (logf := logger.Warn) is
// checked like the call of the method. The key/value pairs of a call with
// args... are checked where they are written: in a []any literal and in an
// append to the variable. What a function returns, and a method passed to
// another function, are not followed.
//
// A message may be a parameter of the enclosing function or the result of
// fmt.Sprintf with a format that is not a constant: that is an adapter
// forwarding the messages of another logging API. A line with the comment
// //logcheck:ignore at its end, or below a line that holds nothing else, is
// not checked (for what the rules can't see: a message forwarded from a
// plugin, say). Generated files are not checked.
//
// Run it with go vet:
//
//	go -C tools build -o /tmp/logcheck ./logcheck/cmd/logcheck
//	go vet -vettool=/tmp/logcheck ./...
//
// or on its own (logcheck ./...), where -fix applies the suggested fixes.
package logcheck

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// Analyzer reports the hclog calls that break the log convention.
var Analyzer = &analysis.Analyzer{
	Name:     "logcheck",
	Doc:      "check that hclog calls follow the log convention of the agent (keys, constant messages)",
	URL:      "https://github.com/bacanoo-io/norca/tree/main/norca/tools/logcheck",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

const hclogPath = "github.com/hashicorp/go-hclog"

// msgIndex maps the logging methods of hclog.Logger to the index of their
// message argument; With has none (-1).
var msgIndex = map[string]int{
	"Trace": 0, "Debug": 0, "Info": 0, "Warn": 0, "Error": 0,
	"Log":  1,
	"With": -1,
}

var (
	snakeKey = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	// The blank is a flag of fmt too, but not here: "90% full".
	formatVerb = regexp.MustCompile(`%[-+#0]*[0-9]*(\.[0-9]+)?[vsdqxXtfgeTp]`)
)

func run(pass *analysis.Pass) (any, error) {
	ins, ok := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	if !ok {
		return nil, fmt.Errorf("logcheck: no inspector result")
	}
	c := &checker{
		pass:    pass,
		logger:  findLogger(pass.Pkg),
		params:  map[types.Object]bool{},
		ignored: map[*token.File]map[int]bool{},
		methods: map[types.Object]string{},
		values:  map[types.Object][]assigned{},
	}
	skip := map[*token.File]bool{}
	for _, f := range pass.Files {
		tf := pass.Fset.File(f.Pos())
		if ast.IsGenerated(f) {
			skip[tf] = true
			continue
		}
		c.collectParams(f)
		c.collectValues(f)
		if err := c.collectIgnores(f); err != nil {
			return nil, err
		}
	}
	ins.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call, ok := n.(*ast.CallExpr)
		if !ok || skip[pass.Fset.File(call.Pos())] {
			return
		}
		c.checkCall(call)
	})
	return nil, nil
}

type checker struct {
	pass   *analysis.Pass
	logger *types.Interface
	// params holds the parameters of the functions of the package: a
	// message that is one is forwarded.
	params map[types.Object]bool
	// ignored holds the lines that //logcheck:ignore leaves out, per file.
	ignored map[*token.File]map[int]bool
	// methods holds the variables that a logging method is assigned to, with
	// the name of the method.
	methods map[types.Object]string
	// values holds what is assigned to the []any variables of the package,
	// until it is checked.
	values map[types.Object][]assigned
}

// assigned is a value assigned to a variable, with the block it is done in.
type assigned struct {
	value ast.Expr
	block ast.Node
}

// collectValues records the logging methods and the lists of arguments that
// are assigned to variables.
func (c *checker) collectValues(f *ast.File) {
	record := func(names, values []ast.Expr, stack []ast.Node) {
		if len(names) != len(values) {
			return
		}
		for i, value := range values {
			name, ok := names[i].(*ast.Ident)
			if !ok {
				continue
			}
			obj := c.pass.TypesInfo.ObjectOf(name)
			if obj == nil {
				continue
			}
			if method, isExpr := c.logMethod(value); method != "" && !isExpr {
				c.methods[obj] = method
			}
			if isAnySlice(obj.Type()) {
				c.values[obj] = append(c.values[obj], assigned{value: value, block: innermostBlock(stack)})
			}
		}
	}
	ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			record(n.Lhs, n.Rhs, stack)
		case *ast.ValueSpec:
			names := make([]ast.Expr, len(n.Names))
			for i, name := range n.Names {
				names[i] = name
			}
			record(names, n.Values, stack)
		}
		return true
	})
}

// innermostBlock returns the last node of the stack that is a block of
// statements, or the file.
func innermostBlock(stack []ast.Node) ast.Node {
	for _, n := range slices.Backward(stack) {
		switch n.(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			return n
		}
	}
	return stack[0]
}

func (c *checker) collectParams(f *ast.File) {
	ast.Inspect(f, func(n ast.Node) bool {
		var ft *ast.FuncType
		switch fn := n.(type) {
		case *ast.FuncDecl:
			ft = fn.Type
		case *ast.FuncLit:
			ft = fn.Type
		default:
			return true
		}
		for _, field := range ft.Params.List {
			for _, name := range field.Names {
				if obj := c.pass.TypesInfo.Defs[name]; obj != nil {
					c.params[obj] = true
				}
			}
		}
		return true
	})
}

// collectIgnores records the lines without a check: the line of a comment at
// the end of a line, the next line for a comment that stands alone.
func (c *checker) collectIgnores(f *ast.File) error {
	tf := c.pass.Fset.File(f.Pos())
	var src []byte
	for _, cg := range f.Comments {
		for _, cm := range cg.List {
			if !strings.HasPrefix(cm.Text, "//logcheck:ignore") {
				continue
			}
			if src == nil {
				var err error
				if src, err = c.pass.ReadFile(tf.Name()); err != nil {
					return err
				}
				c.ignored[tf] = map[int]bool{}
			}
			line := tf.Line(cm.Pos())
			before := src[tf.Offset(tf.LineStart(line)):tf.Offset(cm.Pos())]
			if len(bytes.TrimSpace(before)) == 0 {
				line++
			}
			c.ignored[tf][line] = true
		}
	}
	return nil
}

func (c *checker) isIgnored(n ast.Node) bool {
	tf := c.pass.Fset.File(n.Pos())
	return c.ignored[tf][tf.Line(n.Pos())]
}

// findLogger returns the hclog.Logger interface if the package imports
// hclog, directly or through its imports.
func findLogger(pkg *types.Package) *types.Interface {
	seen := map[*types.Package]bool{}
	var find func(p *types.Package) *types.Interface
	find = func(p *types.Package) *types.Interface {
		if p == nil || seen[p] {
			return nil
		}
		seen[p] = true
		if p.Path() == hclogPath {
			if obj := p.Scope().Lookup("Logger"); obj != nil {
				if iface, ok := obj.Type().Underlying().(*types.Interface); ok {
					return iface
				}
			}
			return nil
		}
		for _, imp := range p.Imports() {
			if iface := find(imp); iface != nil {
				return iface
			}
		}
		return nil
	}
	return find(pkg)
}

// logMethod returns the name of the hclog.Logger method that the function
// expression fun is, or "" if it is none. isExpr reports a method expression
// (hclog.Logger.Warn), whose first argument is the logger.
func (c *checker) logMethod(fun ast.Expr) (name string, isExpr bool) {
	fun = ast.Unparen(fun)
	if id, ok := fun.(*ast.Ident); ok {
		return c.methods[c.pass.TypesInfo.ObjectOf(id)], false
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if _, ok := msgIndex[sel.Sel.Name]; !ok {
		return "", false
	}
	s := c.pass.TypesInfo.Selections[sel]
	if s == nil {
		return "", false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok {
		return "", false
	}
	isExpr = s.Kind() == types.MethodExpr
	if fn.Pkg() != nil && fn.Pkg().Path() == hclogPath {
		return sel.Sel.Name, isExpr
	}
	if c.logger != nil && (types.Implements(s.Recv(), c.logger) || types.Implements(types.NewPointer(s.Recv()), c.logger)) {
		return sel.Sel.Name, isExpr
	}
	return "", false
}

func (c *checker) checkCall(call *ast.CallExpr) {
	method, isExpr := c.logMethod(call.Fun)
	if method == "" || c.isIgnored(call) {
		return
	}
	args := call.Args
	if isExpr {
		args = args[min(1, len(args)):]
	}
	if idx := msgIndex[method]; idx >= 0 {
		if len(args) <= idx {
			return
		}
		c.checkMessage(args[idx])
		args = args[idx+1:]
	}
	if call.Ellipsis != token.NoPos {
		if len(args) > 0 {
			c.checkList(args[len(args)-1], nil)
		}
		return
	}
	c.checkPairs(call.Lparen, args, nil)
}

// checkPairs checks key/value arguments that are written one after the other;
// before holds the keys that are logged with them. It returns their keys.
func (c *checker) checkPairs(pos token.Pos, args []ast.Expr, before map[string]bool) map[string]bool {
	if len(args)%2 != 0 && !c.isStacktrace(args[len(args)-1]) {
		c.pass.Reportf(pos, "odd number of key/value arguments (%d)", len(args))
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(args); i += 2 {
		key := c.checkPair(args[i], args[i+1])
		if key != "" && (seen[key] || before[key]) {
			c.pass.Reportf(args[i].Pos(), "key %q is logged twice", key)
		}
		seen[key] = true
	}
	return seen
}

// checkVariable checks the pairs of all the lists that are assigned to the
// variable obj.
func (c *checker) checkVariable(obj types.Object) {
	values := c.values[obj]
	// Taken out: an append names the variable again, and another call may have
	// the same list.
	delete(c.values, obj)
	keys := make([]map[string]bool, len(values))
	for i, v := range values {
		before := map[string]bool{}
		if c.appendsTo(v.value, obj) {
			// The pairs of the same block, or of one around it, are in the
			// list already. Those of another branch may not be.
			for j, prev := range values[:i] {
				if prev.block.Pos() <= v.value.Pos() && v.value.End() <= prev.block.End() {
					maps.Copy(before, keys[j])
				}
			}
		}
		keys[i] = c.checkList(v.value, before)
	}
}

// checkList checks the key/value pairs of a list that is passed as args...,
// where they are written: in a []any literal, in an append, or in what is
// assigned to a variable. It returns the keys of a literal and of an append;
// before holds those that the list has already.
func (c *checker) checkList(list ast.Expr, before map[string]bool) map[string]bool {
	list = ast.Unparen(list)
	if c.isIgnored(list) {
		return nil
	}
	switch list := list.(type) {
	case *ast.Ident:
		c.checkVariable(c.pass.TypesInfo.ObjectOf(list))
	case *ast.CompositeLit:
		return c.checkPairs(list.Lbrace, list.Elts, before)
	case *ast.CallExpr:
		if !c.isAppend(list) {
			return nil
		}
		keys := map[string]bool{}
		maps.Copy(keys, before)
		maps.Copy(keys, c.checkList(list.Args[0], before))
		if list.Ellipsis != token.NoPos {
			maps.Copy(keys, c.checkList(list.Args[1], keys))
		} else {
			maps.Copy(keys, c.checkPairs(list.Lparen, list.Args[1:], keys))
		}
		return keys
	}
	return nil
}

func (c *checker) isAppend(call *ast.CallExpr) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok || len(call.Args) == 0 {
		return false
	}
	b, ok := c.pass.TypesInfo.Uses[id].(*types.Builtin)
	return ok && b.Name() == "append"
}

// appendsTo reports whether e is an append to the variable obj.
func (c *checker) appendsTo(e ast.Expr, obj types.Object) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || !c.isAppend(call) {
		return false
	}
	id, ok := ast.Unparen(call.Args[0]).(*ast.Ident)
	return ok && c.pass.TypesInfo.ObjectOf(id) == obj
}

// isAnySlice reports whether t is []any.
func isAnySlice(t types.Type) bool {
	s, ok := t.Underlying().(*types.Slice)
	if !ok {
		return false
	}
	i, ok := s.Elem().Underlying().(*types.Interface)
	return ok && i.Empty()
}

// isStacktrace reports whether e is an hclog.CapturedStacktrace, which hclog
// takes as a last argument without a key.
func (c *checker) isStacktrace(e ast.Expr) bool {
	return isNamed(c.pass.TypesInfo.TypeOf(e), hclogPath, "CapturedStacktrace")
}

func (c *checker) checkMessage(msg ast.Expr) {
	tv := c.pass.TypesInfo.Types[msg]
	if tv.Value != nil {
		if tv.Value.Kind() == constant.String {
			c.checkMessageText(msg, constant.StringVal(tv.Value))
		}
		return
	}
	if id, ok := ast.Unparen(msg).(*ast.Ident); ok && c.params[c.pass.TypesInfo.Uses[id]] {
		return // forwarded
	}
	if call, ok := ast.Unparen(msg).(*ast.CallExpr); ok {
		switch name := c.fmtFunc(call); {
		case name == "Sprintf" && len(call.Args) > 0 && c.pass.TypesInfo.Types[call.Args[0]].Value == nil:
			return // a printf-style API forwarded
		case strings.HasPrefix(name, "Sprint"):
			c.pass.Reportf(msg.Pos(), "message built with fmt: use a constant message and key/value pairs")
			return
		}
	}
	c.pass.Reportf(msg.Pos(), "message is not a constant: use a constant message and key/value pairs")
}

// fmtFunc returns the name of the function of fmt that call calls, or "".
func (c *checker) fmtFunc(call *ast.CallExpr) string {
	if fn := c.calledFunc(call); fn != nil && fn.Pkg().Path() == "fmt" {
		return fn.Name()
	}
	return ""
}

// calledFunc returns the function of a package that call calls, or nil.
func (c *checker) calledFunc(call *ast.CallExpr) *types.Func {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || c.pass.TypesInfo.Selections[sel] != nil {
		return nil
	}
	fn, _ := c.pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	return fn
}

func (c *checker) checkMessageText(msg ast.Expr, text string) {
	lit, isLit := ast.Unparen(msg).(*ast.BasicLit)
	fixed := text
	var problems []string
	if strings.HasSuffix(text, ".") && !strings.HasSuffix(text, "..") {
		fixed = strings.TrimSuffix(fixed, ".")
		problems = append(problems, "ends with a period")
	}
	if r, size := utf8.DecodeRuneInString(text); unicode.IsUpper(r) && !isIdentifier(firstWord(text)) {
		if next, _ := utf8.DecodeRuneInString(text[size:]); unicode.IsLower(next) {
			fixed = string(unicode.ToLower(r)) + fixed[size:]
			problems = append(problems, "starts with a capital letter")
		}
	}
	if formatVerb.MatchString(text) {
		c.pass.Reportf(msg.Pos(), "message holds a format verb: hclog does not format messages; use key/value pairs")
	}
	if len(problems) == 0 {
		return
	}
	d := analysis.Diagnostic{
		Pos:     msg.Pos(),
		Message: "message " + strings.Join(problems, " and ") + ": write it in lower case without a trailing period",
	}
	if isLit && lit.Kind == token.STRING {
		d.SuggestedFixes = []analysis.SuggestedFix{{
			Message:   "rewrite the message",
			TextEdits: []analysis.TextEdit{{Pos: lit.Pos(), End: lit.End(), NewText: []byte(strconv.Quote(fixed))}},
		}}
	}
	c.pass.Report(d)
}

// firstWord returns the text up to the first space or punctuation.
func firstWord(text string) string {
	if i := strings.IndexAny(text, " :,;.()"); i >= 0 {
		return text[:i]
	}
	return text
}

// isIdentifier reports whether a word is written like a Go identifier or
// an acronym (UpsertJob, IPv4): an upper case letter after its first one.
func isIdentifier(word string) bool {
	for i, r := range word {
		if i > 0 && unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

// checkPair checks a key/value pair and returns the key the convention
// wants for it ("" for a key that is not a constant).
func (c *checker) checkPair(keyExpr, value ast.Expr) string {
	tv := c.pass.TypesInfo.Types[keyExpr]
	if tv.Value == nil || tv.Value.Kind() != constant.String {
		c.pass.Reportf(keyExpr.Pos(), "key is not a constant string")
		return ""
	}
	key := c.checkKey(keyExpr, constant.StringVal(tv.Value))
	c.checkValue(keyExpr, key, value)
	return key
}

// checkKey reports a key that breaks the convention and returns the key the
// convention wants.
func (c *checker) checkKey(keyExpr ast.Expr, key string) string {
	want := key
	var why string
	if !snakeKey.MatchString(key) {
		want = snakeCase(key)
		why = "is not lower snake_case"
	}
	if r, ok := renamed[want]; ok {
		want = r
		why = "is not the key of the convention"
	}
	if !snakeKey.MatchString(want) {
		c.pass.Reportf(keyExpr.Pos(), "key %q is not lower snake_case", key)
		return key
	}
	if want != key {
		c.reportKey(keyExpr, fmt.Sprintf("key %q %s: use %q", key, why, want), want)
		return want
	}
	if advice, ok := ambiguous[key]; ok {
		c.pass.Reportf(keyExpr.Pos(), "key %q is ambiguous: %s", key, advice)
		return key
	}
	if pkg, ok := reserved[key]; ok && !strings.HasSuffix(c.pass.Pkg.Path(), "/"+pkg) {
		c.pass.Reportf(keyExpr.Pos(), "key %q is reserved for %s", key, pkg)
	}
	return key
}

func (c *checker) reportKey(keyExpr ast.Expr, msg, want string) {
	d := analysis.Diagnostic{Pos: keyExpr.Pos(), Message: msg}
	if lit, ok := ast.Unparen(keyExpr).(*ast.BasicLit); ok && lit.Kind == token.STRING {
		d.SuggestedFixes = []analysis.SuggestedFix{{
			Message:   "rename the key to " + want,
			TextEdits: []analysis.TextEdit{{Pos: lit.Pos(), End: lit.End(), NewText: []byte(strconv.Quote(want))}},
		}}
	}
	c.pass.Report(d)
}

func (c *checker) checkValue(keyExpr ast.Expr, key string, value ast.Expr) {
	t := c.pass.TypesInfo.TypeOf(value)
	if t == nil {
		return
	}
	if name := c.secretIn(value); name != "" {
		c.pass.Reportf(value.Pos(), "%s is a secret and is never logged", name)
		return
	}
	if isErrorType(t) && key != "error" && key != "errors" && !strings.HasSuffix(key, "_error") {
		c.pass.Reportf(keyExpr.Pos(), "key %q holds an error: use \"error\" (or a key ending in _error)", key)
	}
	if name, ok := c.objectType(t); ok {
		c.reportObject(keyExpr, value, name)
		return
	}
	if name, ok := c.objectType(elemType(t)); ok {
		c.pass.Reportf(value.Pos(), "whole %ss are logged: log the %s of each", name, objectTypes[name].field)
		return
	}
	// hclog.Fmt("%#v", obj): the object formatted as a whole.
	if call, ok := ast.Unparen(value).(*ast.CallExpr); ok && isNamed(t, hclogPath, "Format") {
		for _, a := range call.Args[min(1, len(call.Args)):] {
			t := c.pass.TypesInfo.TypeOf(a)
			name, ok := c.objectType(t)
			if !ok {
				name, ok = c.objectType(elemType(t))
			}
			if ok {
				ref := objectTypes[name]
				c.pass.Reportf(value.Pos(), "a %s is formatted as a whole: log its %s as %q", name, ref.field, ref.key)
			}
		}
	}
}

// secretIn returns the name of a secret field whose value, or a part of it, is
// in the value of e, or "". A number or a bool made of it (its length, whether
// it is set) is no secret, and neither is what another function returns for
// it, except those that only format, cut or join text.
func (c *checker) secretIn(e ast.Expr) string {
	e = ast.Unparen(e)
	if b, ok := typeUnderlying(c.pass.TypesInfo.TypeOf(e)).(*types.Basic); ok && b.Info()&(types.IsBoolean|types.IsNumeric) != 0 {
		return ""
	}
	var parts []ast.Expr
	switch e := e.(type) {
	case *ast.SelectorExpr:
		if r, size := utf8.DecodeRuneInString(e.Sel.Name); secretFields[string(unicode.ToUpper(r))+e.Sel.Name[size:]] {
			return e.Sel.Name
		}
	case *ast.SliceExpr:
		parts = append(parts, e.X)
	case *ast.IndexExpr:
		parts = append(parts, e.X)
	case *ast.StarExpr:
		parts = append(parts, e.X)
	case *ast.UnaryExpr:
		parts = append(parts, e.X)
	case *ast.BinaryExpr:
		parts = append(parts, e.X, e.Y)
	case *ast.KeyValueExpr:
		parts = append(parts, e.Value)
	case *ast.CompositeLit:
		parts = e.Elts
	case *ast.CallExpr:
		fn := c.calledFunc(e)
		if c.pass.TypesInfo.Types[e.Fun].IsType() || c.isAppend(e) ||
			fn != nil && textPackages[fn.Pkg().Path()] {
			parts = e.Args
		}
	}
	for _, p := range parts {
		if name := c.secretIn(p); name != "" {
			return name
		}
	}
	return ""
}

// textPackages are the packages whose functions return the text they get.
var textPackages = map[string]bool{"fmt": true, "strings": true, "bytes": true, "strconv": true, hclogPath: true}

func typeUnderlying(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	return t.Underlying()
}

// elemType returns the type of the elements of a slice, an array or a map, or
// nil.
func elemType(t types.Type) types.Type {
	switch t := typeUnderlying(t).(type) {
	case *types.Slice:
		return t.Elem()
	case *types.Array:
		return t.Elem()
	case *types.Map:
		return t.Elem()
	}
	return nil
}

// objectType returns the name of the structs type that t is, or points to,
// if it is one of objectTypes.
func (c *checker) objectType(t types.Type) (string, bool) {
	if t == nil {
		return "", false
	}
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != structsPath {
		return "", false
	}
	_, ok = objectTypes[named.Obj().Name()]
	return named.Obj().Name(), ok
}

func (c *checker) reportObject(keyExpr, value ast.Expr, name string) {
	ref := objectTypes[name]
	d := analysis.Diagnostic{
		Pos:     value.Pos(),
		Message: fmt.Sprintf("a whole %s is logged: log its %s as %q", name, ref.field, ref.key),
	}
	if name == "NamespacedID" {
		d.Message = fmt.Sprintf("a whole %s is logged: log its ID as %q and its Namespace as \"namespace\"", name, ref.key)
	}
	lit, isLit := ast.Unparen(keyExpr).(*ast.BasicLit)
	base, simple := simpleExpr(value)
	if isLit && lit.Kind == token.STRING && simple {
		var newValue string
		switch {
		case name == "NamespacedID":
			// x.NamespacedID() or a NamespacedID value: its two fields.
			if call, ok := ast.Unparen(value).(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "NamespacedID" && len(call.Args) == 0 {
					base = types.ExprString(sel.X)
				}
			}
			newValue = base + ".ID, \"namespace\", " + base + ".Namespace"
		default:
			newValue = base + "." + ref.field
		}
		d.SuggestedFixes = []analysis.SuggestedFix{{
			Message: "log the " + ref.field,
			TextEdits: []analysis.TextEdit{
				{Pos: lit.Pos(), End: lit.End(), NewText: []byte(strconv.Quote(ref.key))},
				{Pos: value.Pos(), End: value.End(), NewText: []byte(newValue)},
			},
		}}
	}
	c.pass.Report(d)
}

// simpleExpr returns the source of an identifier, a selector chain or a
// method call without arguments on one, which a fix may extend.
func simpleExpr(e ast.Expr) (string, bool) {
	e = ast.Unparen(e)
	ok := true
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident, *ast.SelectorExpr, nil:
		case *ast.CallExpr:
			if len(n.Args) > 0 {
				ok = false
			}
		default:
			ok = false
		}
		return ok
	})
	return types.ExprString(e), ok
}

var errorInterface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// isErrorType reports whether t is error or a type that implements it.
func isErrorType(t types.Type) bool {
	return types.Implements(t, errorInterface)
}

func isNamed(t types.Type, path, name string) bool {
	if t == nil {
		return false
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == path && named.Obj().Name() == name
}

// snakeCase turns camelCase, dotted and dashed keys into lower snake_case.
func snakeCase(key string) string {
	var b strings.Builder
	runes := []rune(key)
	for i, r := range runes {
		switch {
		case r == '.' || r == '-' || r == ' ':
			b.WriteByte('_')
		case unicode.IsUpper(r):
			prevLower := i > 0 && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1]))
			nextLower := i > 0 && i+1 < len(runes) && unicode.IsUpper(runes[i-1]) && unicode.IsLower(runes[i+1])
			if prevLower || nextLower {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
