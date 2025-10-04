package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/sourcegraph/jsonrpc2"
	tree_sitter "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_html "github.com/tree-sitter/tree-sitter-html/bindings/go"
	tree_sitter_javascript "github.com/tree-sitter/tree-sitter-javascript/bindings/go"
	lsp "go.lsp.dev/protocol"
	"os"
	"slices"
	"strings"
)

var (
	attributes = [...]string{
		"x-data", "x-bind", "x-on", "x-text", "x-html", "x-model",
		"x-show", "x-transition", "x-for", "x-if", "x-init",
		"x-effect", "x-ref", "x-cloak", "x-ignore",
	}

	htmlLanguage = tree_sitter.NewLanguage(tree_sitter_html.Language())
	jsLanguage   = tree_sitter.NewLanguage(tree_sitter_javascript.Language())

	documents = make(map[lsp.DocumentURI]string)
)

func matchesIter(source, queryStr string, lang *tree_sitter.Language) tree_sitter.QueryMatches {
	parser := tree_sitter.NewParser()
	parser.SetLanguage(lang)
	query, _ := tree_sitter.NewQuery(lang, queryStr)
	if query == nil {
		return tree_sitter.QueryMatches{}
	}
	return tree_sitter.NewQueryCursor().Matches(query, parser.Parse([]byte(source), nil).RootNode(), []byte(source))
}

func capturesText(source, queryStr string, lang *tree_sitter.Language) (results []string) {
	matches := matchesIter(source, queryStr, lang)
	for match := matches.Next(); match != nil; match = matches.Next() {
		for _, capture := range match.Captures {
			results = append(results, capture.Node.Utf8Text([]byte(source)))
		}
	}
	return
}

func handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	switch req.Method {
	case "initialize":
		return lsp.InitializeResult{
			Capabilities: lsp.ServerCapabilities{
				TextDocumentSync:   &lsp.TextDocumentSyncOptions{Change: lsp.TextDocumentSyncKindFull, Save: &lsp.SaveOptions{IncludeText: true}},
				CompletionProvider: &lsp.CompletionOptions{TriggerCharacters: []string{"-"}},
			},
		}, nil
	case "initialized", "shutdown":
		return nil, nil
	case "exit":
		conn.Close()
		return nil, nil
	case "textDocument/didOpen":
		var params lsp.DidOpenTextDocumentParams
		if err := json.Unmarshal(*req.Params, &params); err != nil {
			return nil, err
		}
		documents[params.TextDocument.URI] = params.TextDocument.Text
		return nil, nil
	case "textDocument/didChange":
		var params lsp.DidChangeTextDocumentParams
		if err := json.Unmarshal(*req.Params, &params); err != nil {
			return nil, err
		}
		if n := len(params.ContentChanges); n > 0 {
			documents[params.TextDocument.URI] = params.ContentChanges[n-1].Text
		}
		return nil, nil
	case "textDocument/didSave":
		var params lsp.DidSaveTextDocumentParams
		if err := json.Unmarshal(*req.Params, &params); err != nil {
			return nil, err
		}

		if params.Text == "" {
			params.Text = documents[params.TextDocument.URI]
		}

		source := []byte(params.Text)
		diagnostics := []lsp.Diagnostic{}

		type RowRange struct{ start, end uint }
		type Attr struct {
			nameNode, valNode tree_sitter.Node
			rows              RowRange
		}

		scopeMap := make(map[RowRange][]string)
		var attrs []Attr

		matches := matchesIter(params.Text, `(element (start_tag (attribute (attribute_name) @attr-name (quoted_attribute_value) @attr-value))) @element`, htmlLanguage)
		for match := matches.Next(); match != nil; match = matches.Next() {
			var nameNode, valNode tree_sitter.Node
			var rows RowRange
			for _, c := range match.Captures {
				switch c.Index {
				case 0:
					nameNode = c.Node
				case 1:
					valNode = c.Node
				case 2:
					rows = RowRange{c.Node.StartPosition().Row, c.Node.EndPosition().Row}
				}
			}

			attrs = append(attrs, Attr{nameNode, valNode, rows})

			attrName := nameNode.Utf8Text(source)
			attrName, _, _ = strings.Cut(attrName, ":")

			if strings.HasPrefix(attrName, "x-") && !slices.Contains(attributes[:], attrName) {
				start, end := nameNode.StartPosition(), nameNode.EndPosition()
				diagnostics = append(diagnostics, lsp.Diagnostic{
					Range:    lsp.Range{Start: lsp.Position{Line: uint32(start.Row), Character: uint32(start.Column)}, End: lsp.Position{Line: uint32(end.Row), Character: uint32(end.Column)}},
					Severity: lsp.DiagnosticSeverityWarning,
					Message:  fmt.Sprintf("Unknown Alpine.js attribute '%s'", attrName),
					Source:   "alpine-lsp",
				})
			}

			if attrName == "x-data" {
				// without it, we'd try to parse "{ test1: false }" (with quotes) instead of { test1: false }
				vars := capturesText(strings.Trim(valNode.Utf8Text(source), `"'`), `(object (pair key: (property_identifier) @var))`, jsLanguage)
				scopeMap[rows] = vars
			}
		}

		for _, attr := range attrs {
			attrName, _, _ := strings.Cut(attr.nameNode.Utf8Text(source), ":")
			if !slices.Contains([]string{"x-show", "x-on", "x-bind", "x-if"}, attrName) {
				continue
			}

			identifiers := capturesText(strings.Trim(attr.valNode.Utf8Text(source), `"'`), `(identifier) @id`, jsLanguage)
			if len(identifiers) == 0 {
				continue
			}

			var referableVars []string
			for scopeRange, vars := range scopeMap {
				if scopeRange.start <= attr.rows.start && scopeRange.end >= attr.rows.end {
					referableVars = append(referableVars, vars...)
				}
			}

			for _, id := range identifiers {
				if slices.Contains([]string{"true", "false", "null", "undefined"}, id) || slices.Contains(referableVars, id) {
					continue
				}
				start, end := attr.valNode.StartPosition(), attr.valNode.EndPosition()
				diagnostics = append(diagnostics, lsp.Diagnostic{
					Range:    lsp.Range{Start: lsp.Position{Line: uint32(start.Row), Character: uint32(start.Column)}, End: lsp.Position{Line: uint32(end.Row), Character: uint32(end.Column)}},
					Severity: lsp.DiagnosticSeverityWarning,
					Message:  fmt.Sprintf("Undefined variable '%s' in Alpine.js expression", id),
					Source:   "alpine-lsp",
				})
				break
			}
		}

		conn.Notify(ctx, "textDocument/publishDiagnostics", lsp.PublishDiagnosticsParams{URI: params.TextDocument.URI, Diagnostics: diagnostics})
		return nil, nil
	case "textDocument/completion":
		var params lsp.CompletionParams
		if err := json.Unmarshal(*req.Params, &params); err != nil {
			return nil, err
		}

		content, ok := documents[params.TextDocument.URI]
		if !ok {
			return nil, nil
		}

		currLine := strings.Split(content, "\n")[params.Position.Line]
		start := int(params.Position.Character) - 1
		for start >= 0 && (currLine[start] >= 'a' && currLine[start] <= 'z' || currLine[start] == '-' || currLine[start] == 'x') {
			start--
		}
		prefix := currLine[start+1 : params.Position.Character]
		if !strings.HasPrefix(prefix, "x-") {
			return nil, nil
		}

		var items []lsp.CompletionItem
		for _, attr := range attributes {
			if strings.HasPrefix(attr, prefix) {
				items = append(items, lsp.CompletionItem{Label: attr, InsertText: strings.TrimPrefix(attr, "x-")})
			}
		}
		return items, nil
	default:
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeMethodNotFound, Message: fmt.Sprintf("method not supported: %s", req.Method)}
	}
}

type stdrwc struct{}

func (stdrwc) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdrwc) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdrwc) Close() error                { return nil }

func main() {
	<-jsonrpc2.NewConn(context.Background(), jsonrpc2.NewBufferedStream(stdrwc{}, jsonrpc2.VSCodeObjectCodec{}), jsonrpc2.HandlerWithError(handle)).DisconnectNotify()
}
