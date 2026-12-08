package protoc

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/easyp-tech/easyprotoc/internal/linker"
	"github.com/easyp-tech/easyprotoc/internal/options"
	"github.com/easyp-tech/easyprotoc/internal/sourceinfo"
	"github.com/easyp-tech/easyprotoc/lexer"
	"github.com/easyp-tech/easyprotoc/parser"
)

// LSPSession maintains an in-memory indexed workspace of parsed protobuf files,
// overlays for unsaved editor buffers, per-file diagnostics, and semantic queries.
type LSPSession struct {
	mu           sync.Mutex
	symTable     *linker.SymbolTable
	importPaths  []string
	variant      string
	cfg          *compileConfig
	overlays     map[string][]byte
	rawSrc       map[string][]byte
	lineIdx      map[string]cachedLineIndex
	diags        map[string][]LSPDiagnostic
	comments     map[string]cachedComments
	workspaceSet map[string]bool
}

type cachedLineIndex struct {
	src []byte
	li  *lineIndex
}

type cachedComments struct {
	ast   *parser.ASTFile
	table *sourceinfo.CommentTable
}

// NewLSPSession indexes a workspace of .proto files and their transitive imports.
// Syntax, import, and semantic errors are recorded per file instead of aborting
// session initialization so editor features remain available while files are edited.
func NewLSPSession(ctx context.Context, files []string, opts ...Option) (*LSPSession, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	cfg := &compileConfig{
		variant:  "auto",
		strategy: "auto",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}

	importPaths, readFile, resolvePath := cfg.sources(ctx, true)
	threads := cfg.concurrency
	if threads <= 0 {
		threads = runtime.NumCPU()
	}

	s := &LSPSession{
		importPaths:  importPaths,
		variant:      cfg.variant,
		cfg:          cfg,
		overlays:     make(map[string][]byte),
		rawSrc:       make(map[string][]byte),
		lineIdx:      make(map[string]cachedLineIndex),
		diags:        make(map[string][]LSPDiagnostic),
		comments:     make(map[string]cachedComments),
		workspaceSet: make(map[string]bool, len(files)),
	}

	parsed := make(map[string]*parser.ASTFile, len(files))
	importDiags := make(map[string][]LSPDiagnostic)

	// Preload and parse initial files concurrently.
	type preloadItem struct {
		canonical string
		src       []byte
		ast       *parser.ASTFile
		err       error
	}
	preloaded := make([]preloadItem, len(files))
	if len(files) > 0 {
		workerCount := threads
		if workerCount > len(files) {
			workerCount = len(files)
		}
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workerCount)
		for w := 0; w < workerCount; w++ {
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(files) {
						return
					}
					if ctx != nil && ctx.Err() != nil {
						preloaded[idx].err = ctx.Err()
						return
					}
					canon, _, rErr := resolvePath(files[idx])
					if rErr != nil {
						preloaded[idx].err = rErr
						continue
					}
					src, rErr := readFile(canon)
					if rErr != nil {
						preloaded[idx].err = rErr
						continue
					}
					ast, pErr := parseProtoSource(canon, src)
					preloaded[idx] = preloadItem{
						canonical: canon,
						src:       src,
						ast:       ast,
						err:       pErr,
					}
				}
			}()
		}
		wg.Wait()
	}

	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	preloadedByCanon := make(map[string]preloadItem, len(files))
	initialCanons := make([]string, 0, len(files))
	for _, item := range preloaded {
		if item.err != nil || item.canonical == "" {
			continue
		}
		if _, dup := preloadedByCanon[item.canonical]; dup {
			continue
		}
		preloadedByCanon[item.canonical] = item
		initialCanons = append(initialCanons, item.canonical)
		s.workspaceSet[item.canonical] = true
	}

	// Collect transitive imports in topological order, tolerating missing imports and syntax errors.
	var ordered []*parser.ASTFile
	visited := make(map[string]bool, len(initialCanons)*2)
	visiting := make(map[string]bool)

	var visit func(path string) bool
	visit = func(path string) bool {
		clean := normalizeCanonical(path)
		if visited[clean] {
			return true
		}
		if visiting[clean] {
			return true
		}

		var ast *parser.ASTFile
		var src []byte
		if item, ok := preloadedByCanon[clean]; ok {
			ast = item.ast
			src = item.src
		} else {
			canon, _, rErr := resolvePath(clean)
			if rErr != nil {
				return false
			}
			clean = canon
			if visited[clean] || visiting[clean] {
				return true
			}
			var err error
			src, err = readFile(clean)
			if err != nil {
				return false
			}
			ast, err = parseProtoSource(clean, src)
			if err != nil && ast == nil {
				return false
			}
		}

		visiting[clean] = true
		s.rawSrc[clean] = src
		if hasSyntaxErrors(ast) {
			li := s.getLineIndexLocked(clean, src)
			s.diags[clean] = astDiagnosticsToLSP(clean, src, li, ast.Errors)
			placeholder := &parser.ASTFile{
				Path:        clean,
				DisplayPath: clean,
				Src:         src,
				SrcLen:      uint32(len(src)),
			}
			parsed[clean] = placeholder
			visiting[clean] = false
			visited[clean] = true
			ordered = append(ordered, placeholder)
			return true
		}

		for _, imp := range ast.Imports {
			impPath := imp.Path.String(ast.Src)
			if !visit(impPath) {
				li := s.getLineIndexLocked(clean, src)
				importDiags[clean] = append(importDiags[clean], LSPDiagnostic{
					Path:    clean,
					Range:   li.spanToRange(src, imp.Span),
					Message: fmt.Sprintf("Import %q was not found or had errors.", impPath),
				})
			}
		}

		ast.Tokens = nil
		parsed[clean] = ast
		visiting[clean] = false
		visited[clean] = true
		ordered = append(ordered, ast)
		return true
	}

	for _, canon := range initialCanons {
		visit(canon)
	}

	s.symTable = linker.NewSymbolTable(ordered, parsed)
	s.symTable.ResolveTypes()
	s.symTable.Validate()
	options.Evaluate(s.symTable)

	for _, f := range ordered {
		if _, hasSyn := s.diags[f.Path]; hasSyn {
			continue
		}
		src := origSource(f)
		li := s.getLineIndexLocked(f.Path, src)
		var fileDiags []LSPDiagnostic
		fileDiags = append(fileDiags, importDiags[f.Path]...)
		fileDiags = append(fileDiags, astDiagnosticsToLSP(f.Path, src, li, f.Errors)...)
		if len(fileDiags) > 0 {
			s.diags[f.Path] = fileDiags
		}
	}

	return s, nil
}

// DidChange incrementally re-lexes, re-parses, re-links, and optionally generates
// SourceCodeInfo for a modified file in the workspace.
func (s *LSPSession) DidChange(canonicalPath string, src []byte, includeSourceInfo bool) ([]Diagnostic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.symTable == nil {
		return nil, errors.New("LSP session not initialized")
	}
	clean := normalizeCanonical(canonicalPath)
	fileID, ok := s.symTable.FileIDs[clean]
	if !ok {
		return nil, fmt.Errorf("file %q is not in workspace", canonicalPath)
	}

	buf := slices.Clone(src)
	s.overlays[clean] = buf
	s.rawSrc[clean] = buf
	delete(s.lineIdx, clean)

	ast, err := parseProtoSource(clean, buf)
	if err != nil && ast == nil {
		return nil, err
	}
	if hasSyntaxErrors(ast) {
		li := s.getLineIndexLocked(clean, buf)
		s.diags[clean] = astDiagnosticsToLSP(clean, buf, li, ast.Errors)
		return toPublicDiags(ast.Errors), nil
	}

	s.symTable.ReindexFile(fileID, ast)
	s.symTable.ResolveFile(fileID, ast)
	s.symTable.ValidateFile(ast)
	options.EvaluateFile(s.symTable, fileID, ast)

	if includeSourceInfo {
		sci := sourceinfo.Generate(ast, fileID, s.symTable)
		ast.SourceInfoWire = sourceinfo.Serialize(sci)
	}
	ast.Tokens = nil
	delete(s.comments, clean)

	li := s.getLineIndexLocked(clean, buf)
	s.diags[clean] = astDiagnosticsToLSP(clean, buf, li, ast.Errors)
	if len(ast.Errors) > 0 {
		return toPublicDiags(ast.Errors), nil
	}
	return nil, nil
}

// UpsertFile updates or adds an in-memory buffer for canonicalPath and returns its
// current LSP diagnostics. When the updated source contains syntax errors, the
// previously valid AST and symbols for canonicalPath remain available for queries.
func (s *LSPSession) UpsertFile(ctx context.Context, canonicalPath string, src []byte) ([]LSPDiagnostic, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.symTable == nil {
		return nil, errors.New("LSP session not initialized")
	}
	clean := normalizeCanonical(canonicalPath)
	buf := slices.Clone(src)
	s.overlays[clean] = buf
	s.rawSrc[clean] = buf
	s.workspaceSet[clean] = true
	delete(s.lineIdx, clean)

	return s.applySourceLocked(ctx, clean, buf)
}

// CloseOverlay discards the in-memory overlay for canonicalPath and reverts to
// the underlying resolver source if present.
func (s *LSPSession) CloseOverlay(ctx context.Context, canonicalPath string) ([]LSPDiagnostic, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.symTable == nil {
		return nil, errors.New("LSP session not initialized")
	}
	clean := normalizeCanonical(canonicalPath)
	delete(s.overlays, clean)

	src, err := s.readFromBaseLocked(ctx, clean)
	if err != nil {
		if fileID, ok := s.symTable.FileIDs[clean]; ok {
			s.symTable.ClearFileSymbols(fileID)
			s.symTable.Files[fileID] = nil
			s.symTable.RebuildVisibility()
		}
		delete(s.rawSrc, clean)
		delete(s.lineIdx, clean)
		delete(s.diags, clean)
		delete(s.comments, clean)
		return nil, nil
	}

	s.rawSrc[clean] = src
	delete(s.lineIdx, clean)
	return s.applySourceLocked(ctx, clean, src)
}

// FileDiagnostics returns a copy of the latest diagnostics recorded for canonicalPath.
func (s *LSPSession) FileDiagnostics(canonicalPath string) []LSPDiagnostic {
	s.mu.Lock()
	defer s.mu.Unlock()

	clean := normalizeCanonical(canonicalPath)
	return slices.Clone(s.diags[clean])
}

// Files returns the sorted canonical paths currently known to the session.
func (s *LSPSession) Files() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.symTable == nil {
		return nil
	}
	out := make([]string, 0, len(s.symTable.FileIDs))
	for p, id := range s.symTable.FileIDs {
		if int(id) < len(s.symTable.Files) && s.symTable.Files[id] != nil {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// HasFile reports whether canonicalPath is currently indexed in the session.
func (s *LSPSession) HasFile(canonicalPath string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.symTable == nil {
		return false
	}
	clean := normalizeCanonical(canonicalPath)
	id, ok := s.symTable.FileIDs[clean]
	return ok && int(id) < len(s.symTable.Files) && s.symTable.Files[id] != nil
}

// EnsureFilesLoaded parses, links, and indexes any canonicalPaths (and their
// transitive imports) that are not yet loaded in the session.
func (s *LSPSession) EnsureFilesLoaded(ctx context.Context, canonicalPaths []string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if len(canonicalPaths) == 0 {
		return nil
	}

	s.mu.Lock()
	if s.symTable == nil {
		s.mu.Unlock()
		return errors.New("LSP session not initialized")
	}
	missing := make([]string, 0, len(canonicalPaths))
	seenMissing := make(map[string]bool, len(canonicalPaths))
	for _, p := range canonicalPaths {
		clean := normalizeCanonical(p)
		if clean == "" || seenMissing[clean] {
			continue
		}
		if id, ok := s.symTable.FileIDs[clean]; ok && int(id) < len(s.symTable.Files) && s.symTable.Files[id] != nil {
			continue
		}
		seenMissing[clean] = true
		missing = append(missing, clean)
	}
	if len(missing) == 0 {
		s.mu.Unlock()
		return nil
	}
	overlaysSnap := make(map[string][]byte, len(s.overlays))
	for k, v := range s.overlays {
		overlaysSnap[k] = v
	}
	cfg := s.cfg
	s.mu.Unlock()

	_, readFile, resolvePath := cfg.sources(ctx, true)
	threads := cfg.concurrency
	if threads <= 0 {
		threads = runtime.NumCPU()
	}
	if threads > len(missing) {
		threads = len(missing)
	}

	type loadedItem struct {
		canonical string
		src       []byte
		ast       *parser.ASTFile
		ok        bool
	}
	loaded := make([]loadedItem, len(missing))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(threads)
	for w := 0; w < threads; w++ {
		go func() {
			defer wg.Done()
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(missing) {
					return
				}
				if ctx != nil && ctx.Err() != nil {
					return
				}
				clean := missing[idx]
				var src []byte
				if ov, ok := overlaysSnap[clean]; ok {
					src = ov
				} else {
					canon, _, rErr := resolvePath(clean)
					if rErr != nil {
						continue
					}
					var err error
					src, err = readFile(canon)
					if err != nil {
						continue
					}
					clean = canon
				}
				ast, pErr := parseProtoSource(clean, src)
				if pErr != nil && ast == nil {
					continue
				}
				loaded[idx] = loadedItem{canonical: clean, src: src, ast: ast, ok: true}
			}
		}()
	}
	wg.Wait()

	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	byCanon := make(map[string]loadedItem, len(loaded))
	for _, item := range loaded {
		if item.ok {
			byCanon[item.canonical] = item
		}
	}

	var batch []*parser.ASTFile
	visited := make(map[string]bool, len(byCanon)*2)
	visiting := make(map[string]bool)
	importDiags := make(map[string][]LSPDiagnostic)

	var collect func(path string) bool
	collect = func(path string) bool {
		clean := normalizeCanonical(path)
		if id, ok := s.symTable.FileIDs[clean]; ok && int(id) < len(s.symTable.Files) && s.symTable.Files[id] != nil {
			return true
		}
		if visited[clean] || visiting[clean] {
			return true
		}

		var ast *parser.ASTFile
		var src []byte
		if item, ok := byCanon[clean]; ok {
			ast = item.ast
			src = item.src
		} else {
			if ov, ok := s.overlays[clean]; ok {
				src = ov
			} else {
				var err error
				src, err = s.readFromBaseLocked(ctx, clean)
				if err != nil {
					return false
				}
			}
			var pErr error
			ast, pErr = parseProtoSource(clean, src)
			if pErr != nil && ast == nil {
				return false
			}
		}

		visiting[clean] = true
		s.rawSrc[clean] = src
		delete(s.lineIdx, clean)

		if hasSyntaxErrors(ast) {
			li := s.getLineIndexLocked(clean, src)
			s.diags[clean] = astDiagnosticsToLSP(clean, src, li, ast.Errors)
			visiting[clean] = false
			visited[clean] = true
			return false
		}

		for _, imp := range ast.Imports {
			impPath := imp.Path.String(ast.Src)
			if !collect(impPath) {
				li := s.getLineIndexLocked(clean, src)
				importDiags[clean] = append(importDiags[clean], LSPDiagnostic{
					Path:    clean,
					Range:   li.spanToRange(src, imp.Span),
					Message: fmt.Sprintf("Import %q was not found or had errors.", impPath),
				})
			}
		}

		ast.Tokens = nil
		visiting[clean] = false
		visited[clean] = true
		batch = append(batch, ast)
		return true
	}

	for _, item := range loaded {
		if !item.ok {
			continue
		}
		s.workspaceSet[item.canonical] = true
		collect(item.canonical)
	}

	if len(batch) == 0 {
		return nil
	}

	addedIDs := s.symTable.AddFiles(batch)
	for _, id := range addedIDs {
		if int(id) >= len(s.symTable.Files) || s.symTable.Files[id] == nil {
			continue
		}
		f := s.symTable.Files[id]
		s.symTable.ResolveFile(id, f)
		s.symTable.ValidateFile(f)
		options.EvaluateFile(s.symTable, id, f)

		src := origSource(f)
		li := s.getLineIndexLocked(f.Path, src)
		var fileDiags []LSPDiagnostic
		fileDiags = append(fileDiags, importDiags[f.Path]...)
		fileDiags = append(fileDiags, astDiagnosticsToLSP(f.Path, src, li, f.Errors)...)
		if len(fileDiags) > 0 {
			s.diags[f.Path] = fileDiags
		}
	}
	return nil
}

func (s *LSPSession) applySourceLocked(ctx context.Context, clean string, buf []byte) ([]LSPDiagnostic, error) {
	ast, err := parseProtoSource(clean, buf)
	if err != nil && ast == nil {
		return nil, err
	}
	li := s.getLineIndexLocked(clean, buf)
	if hasSyntaxErrors(ast) {
		diags := astDiagnosticsToLSP(clean, buf, li, ast.Errors)
		s.diags[clean] = diags
		return slices.Clone(diags), nil
	}

	fileID, exists := s.symTable.FileIDs[clean]
	var oldImports []string
	var oldExported map[string]struct{}
	if exists && int(fileID) < len(s.symTable.Files) && s.symTable.Files[fileID] != nil {
		oldAST := s.symTable.Files[fileID]
		oldImports = extractImports(oldAST)
		oldExported = s.exportedSymbolsLocked(fileID)
	}

	newImports := extractImports(ast)
	importsChanged := !exists || !slices.Equal(oldImports, newImports)

	var missingImportDiags []LSPDiagnostic
	if importsChanged {
		for _, imp := range ast.Imports {
			impPath := imp.Path.String(ast.Src)
			if !s.ensureLoadedLocked(ctx, impPath) {
				missingImportDiags = append(missingImportDiags, LSPDiagnostic{
					Path:    clean,
					Range:   li.spanToRange(buf, imp.Span),
					Message: fmt.Sprintf("Import %q was not found or had errors.", impPath),
				})
			}
		}
	}

	ast.Tokens = nil
	if !exists {
		fileID = s.symTable.AddFile(ast)
	} else {
		s.symTable.ReindexFile(fileID, ast)
		if importsChanged {
			s.symTable.RebuildVisibility()
		}
	}

	s.symTable.ResolveFile(fileID, ast)
	s.symTable.ValidateFile(ast)
	options.EvaluateFile(s.symTable, fileID, ast)
	delete(s.comments, clean)

	var fileDiags []LSPDiagnostic
	fileDiags = append(fileDiags, missingImportDiags...)
	fileDiags = append(fileDiags, astDiagnosticsToLSP(clean, buf, li, ast.Errors)...)
	s.diags[clean] = fileDiags

	// Re-validate direct workspace importers when exported symbol names change.
	newExported := s.exportedSymbolsLocked(fileID)
	if !exists || !equalStringSets(oldExported, newExported) {
		for _, depID := range s.symTable.DirectImporters(clean) {
			if int(depID) >= len(s.symTable.Files) || s.symTable.Files[depID] == nil {
				continue
			}
			depPath := s.symTable.Files[depID].Path
			if !s.workspaceSet[depPath] {
				continue
			}
			depSrc, ok := s.rawSrc[depPath]
			if !ok {
				continue
			}
			s.revalidateDependentLocked(depID, depPath, depSrc)
		}
	}

	return slices.Clone(fileDiags), nil
}

func (s *LSPSession) revalidateDependentLocked(depID uint32, depPath string, depSrc []byte) {
	depAST, err := parseProtoSource(depPath, depSrc)
	if err != nil && depAST == nil {
		return
	}
	li := s.getLineIndexLocked(depPath, depSrc)
	if hasSyntaxErrors(depAST) {
		s.diags[depPath] = astDiagnosticsToLSP(depPath, depSrc, li, depAST.Errors)
		return
	}
	depAST.Tokens = nil
	s.symTable.ReindexFile(depID, depAST)
	s.symTable.ResolveFile(depID, depAST)
	s.symTable.ValidateFile(depAST)
	options.EvaluateFile(s.symTable, depID, depAST)
	delete(s.comments, depPath)
	s.diags[depPath] = astDiagnosticsToLSP(depPath, depSrc, li, depAST.Errors)
}

func (s *LSPSession) ensureLoadedLocked(ctx context.Context, path string) bool {
	clean := normalizeCanonical(path)
	if id, ok := s.symTable.FileIDs[clean]; ok && int(id) < len(s.symTable.Files) && s.symTable.Files[id] != nil {
		return true
	}

	var src []byte
	var err error
	if ov, ok := s.overlays[clean]; ok {
		src = ov
	} else {
		src, err = s.readFromBaseLocked(ctx, clean)
		if err != nil {
			return false
		}
	}

	ast, err := parseProtoSource(clean, src)
	if err != nil && ast == nil {
		return false
	}
	s.rawSrc[clean] = src
	delete(s.lineIdx, clean)

	if hasSyntaxErrors(ast) {
		li := s.getLineIndexLocked(clean, src)
		s.diags[clean] = astDiagnosticsToLSP(clean, src, li, ast.Errors)
		return false
	}

	for _, imp := range ast.Imports {
		s.ensureLoadedLocked(ctx, imp.Path.String(ast.Src))
	}

	ast.Tokens = nil
	fileID := s.symTable.AddFile(ast)
	s.symTable.ResolveFile(fileID, ast)
	s.symTable.ValidateFile(ast)
	options.EvaluateFile(s.symTable, fileID, ast)
	li := s.getLineIndexLocked(clean, src)
	s.diags[clean] = astDiagnosticsToLSP(clean, src, li, ast.Errors)
	return true
}

func (s *LSPSession) readFromBaseLocked(ctx context.Context, canonicalPath string) ([]byte, error) {
	_, readFile, resolvePath := s.cfg.sources(ctx, true)
	canon, _, err := resolvePath(canonicalPath)
	if err != nil {
		return nil, err
	}
	return readFile(canon)
}

func (s *LSPSession) exportedSymbolsLocked(fileID uint32) map[string]struct{} {
	if s.symTable == nil || int(fileID) >= len(s.symTable.FileSymbols) {
		return nil
	}
	set := make(map[string]struct{}, len(s.symTable.FileSymbols[fileID]))
	for _, id := range s.symTable.FileSymbols[fileID] {
		if int(id) < len(s.symTable.Symbols) {
			sym := s.symTable.Symbols[id]
			if sym.FullName != "" {
				set[sym.FullName] = struct{}{}
			}
		}
	}
	return set
}

func (s *LSPSession) getLineIndexLocked(canonicalPath string, src []byte) *lineIndex {
	if c, ok := s.lineIdx[canonicalPath]; ok && c.li != nil && sameByteSlice(c.src, src) {
		return c.li
	}
	li := buildLineIndex(src)
	s.lineIdx[canonicalPath] = cachedLineIndex{src: src, li: li}
	return li
}

func sameByteSlice(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

func (s *LSPSession) getCommentsLocked(canonicalPath string, ast *parser.ASTFile) *sourceinfo.CommentTable {
	if cached, ok := s.comments[canonicalPath]; ok && cached.ast == ast && cached.table != nil {
		return cached.table
	}
	src := origSource(ast)
	ts := lexer.NewTokenStream(len(src)/16+8, len(src)/64+8)
	_ = lexer.Lex(src, ts)
	table := sourceinfo.BuildCommentTable(ts, src)
	s.comments[canonicalPath] = cachedComments{ast: ast, table: table}
	return table
}

func parseProtoSource(canonicalPath string, src []byte) (*parser.ASTFile, error) {
	ts := lexer.NewTokenStream(len(src)/16+8, len(src)/64+8)
	if err := lexer.Lex(src, ts); err != nil {
		return nil, err
	}
	p := parser.NewParser(src, ts, canonicalPath)
	ast, err := p.ParseFile()
	if err != nil && (ast == nil || len(ast.Errors) == 0) {
		return ast, err
	}
	return ast, nil
}

func hasSyntaxErrors(ast *parser.ASTFile) bool {
	if ast == nil {
		return true
	}
	for _, d := range ast.Errors {
		if !d.Semantic {
			return true
		}
	}
	return false
}

func extractImports(ast *parser.ASTFile) []string {
	if ast == nil || len(ast.Imports) == 0 {
		return nil
	}
	out := make([]string, len(ast.Imports))
	for i, imp := range ast.Imports {
		out[i] = imp.Path.String(ast.Src)
	}
	return out
}

func normalizeCanonical(path string) string {
	clean := filepath.ToSlash(filepath.Clean(path))
	return strings.TrimPrefix(clean, "./")
}

func equalStringSets(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func toPublicDiags(diags []parser.Diagnostic) []Diagnostic {
	out := make([]Diagnostic, len(diags))
	for i, d := range diags {
		out[i] = fromInternalDiag(d)
	}
	return out
}

func astDiagnosticsToLSP(path string, src []byte, li *lineIndex, diags []parser.Diagnostic) []LSPDiagnostic {
	if len(diags) == 0 {
		return nil
	}
	out := make([]LSPDiagnostic, 0, len(diags))
	for _, d := range diags {
		out = append(out, LSPDiagnostic{
			Path:    path,
			Range:   li.diagToRange(src, d.Line, d.Col),
			Message: d.Message,
			IsWarn:  d.IsWarn,
		})
	}
	return out
}
