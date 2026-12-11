// Command hotpathlog reports Info-level log calls on message hot paths, where
// they run once per message (2026-12-10: one consensus message logged ~117
// times a second, journald dropping millions of lines a day). Per
// docs/telemetry §8 per-message detail is Debug; lifecycle is Info.
//
// A call is on a hot path when it is:
//   - inside a function literal anywhere in the arguments of a pubsub or
//     stream handler registration (Subscribe, SubscribeOnce, SubscribeKeyed,
//     SetStreamHandler), including one wrapped in another call such as
//     saferun.Stream(name, func(...) {...}); or
//   - inside a function whose doc comment carries the //jmdn:hotpath
//     directive. The analyzer does not follow calls; the directive marks the
//     named functions a handler calls on every message.
//
// A call whose line ends with //hotpath:ok <reason> is exempt. The reason is
// required and should name a bounded rate (once per round, once per peer
// connect).
//
// Run: go run ./tools/hotpathlog ./...
package main

import (
	"go/ast"
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/singlechecker"
)

// registrars are the calls whose function-literal arguments run per message.
var registrars = map[string]bool{
	"Subscribe":        true,
	"SubscribeOnce":    true,
	"SubscribeKeyed":   true,
	"SetStreamHandler": true,
}

// Analyzer reports Info-level logging on message hot paths.
var Analyzer = &analysis.Analyzer{
	Name: "hotpathlog",
	Doc:  "reports Info-level logging inside pubsub/stream message handlers (per-message detail is Debug, docs/telemetry §8)",
	Run:  run,
}

func main() { singlechecker.Main(Analyzer) }

func run(pass *analysis.Pass) (any, error) {
	seen := map[token.Pos]bool{}
	for _, f := range pass.Files {
		if strings.HasSuffix(pass.Fset.Position(f.Pos()).Filename, "_test.go") {
			continue
		}
		allowed := allowedLines(pass, f)
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Body != nil && hasHotpathDirective(n.Doc) {
					reportInfo(pass, n.Body, allowed, seen)
				}
			case *ast.CallExpr:
				if registrars[calleeName(n.Fun)] {
					for _, arg := range n.Args {
						ast.Inspect(arg, func(m ast.Node) bool {
							if lit, ok := m.(*ast.FuncLit); ok {
								reportInfo(pass, lit.Body, allowed, seen)
								return false
							}
							return true
						})
					}
				}
			}
			return true
		})
	}
	return nil, nil
}

func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return ""
}

// hasHotpathDirective reads raw comments: CommentGroup.Text() drops
// directive-style lines such as //jmdn:hotpath.
func hasHotpathDirective(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for _, c := range doc.List {
		if strings.TrimSpace(c.Text) == "//jmdn:hotpath" {
			return true
		}
	}
	return false
}

// allowedLines returns the lines carrying //hotpath:ok with a non-empty reason.
func allowedLines(pass *analysis.Pass, f *ast.File) map[int]bool {
	lines := map[int]bool{}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			reason, ok := strings.CutPrefix(c.Text, "//hotpath:ok")
			if ok && strings.TrimSpace(reason) != "" {
				lines[pass.Fset.Position(c.Pos()).Line] = true
			}
		}
	}
	return lines
}

func reportInfo(pass *analysis.Pass, body *ast.BlockStmt, allowed map[int]bool, seen map[token.Pos]bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Info" || !isLogger(sel.X) {
			return true
		}
		if seen[call.Pos()] || allowed[pass.Fset.Position(call.Pos()).Line] {
			return true
		}
		seen[call.Pos()] = true
		pass.Reportf(call.Pos(), "Info-level log on a message hot path: per-message detail is Debug "+
			"(docs/telemetry §8). Use Debug, a metric, or a trailing //hotpath:ok <reason>")
		return true
	})
}

// isLogger matches the receivers jmdn logs through: calls to a function or
// method named like a logger (logger(), broadcastLogger(), pkg.Logger()) and
// identifiers or fields named like a logger.
func isLogger(x ast.Expr) bool {
	switch x := x.(type) {
	case *ast.CallExpr:
		switch fn := x.Fun.(type) {
		case *ast.Ident:
			return strings.Contains(strings.ToLower(fn.Name), "logger")
		case *ast.SelectorExpr:
			return strings.Contains(strings.ToLower(fn.Sel.Name), "logger")
		}
		return false
	case *ast.Ident:
		return strings.Contains(strings.ToLower(x.Name), "logger")
	case *ast.SelectorExpr:
		return strings.Contains(strings.ToLower(x.Sel.Name), "logger")
	}
	return false
}
