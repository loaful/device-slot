// Package archtest holds module-wide architecture rules: one stdout writer,
// narrow process-execution choke points, one environment reader, and privacy
// hygiene (no hardcoded user home paths). Each rule is proven on planted
// violations so a broken checker cannot pass silently.
package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/loaful/device-slot"

// stdoutOwner is the single package allowed to name process stdin/stdout/stderr.
const stdoutOwner = "internal/envelope"

// execOwners are the only packages allowed to start child processes.
var execOwners = map[string]bool{
	"internal/adb":     true,
	"internal/ios":     true,
	"internal/proc":    true,
	"internal/execrun": true,
}

// envOwner is the single package allowed to read real OS environment or cwd/home.
const envOwner = "internal/cli"

// noExecRoots are packages from which os/exec and process-start APIs must be
// transitively unreachable across the entire module import graph (spec §1,
// Goal 03 BOUNDARIES).
var noExecRoots = []string{
	"internal/adbproto",
	"internal/adbbridge",
	"internal/adbadapter",
	"internal/relayproto",
	"internal/route",
	"internal/roomroute",
	"internal/leaseconn",
	"internal/tunnel",
	"internal/broker",
	"internal/lend",
	"internal/lendui",
	"internal/screenui",
	"internal/p2p",
	"internal/screen",
	"internal/ioscap",
	"internal/usbmux",
	"internal/wda",
	// The release client downloads and verifies; delegating to brew and
	// smoke-running a new binary stay in internal/cli via internal/execrun.
	"internal/upgrade",
}

// noTCPListenPkgs are packages forbidden from binding any TCP/UDP/HTTP listener
// (the host bridge and lend worker may only listen on host-chosen AF_UNIX
// sockets; the relay client and E2EE tunnel are strictly dial-only).
var noTCPListenPkgs = []string{
	"internal/adbbridge",
	"internal/relayproto",
	"internal/route",
	"internal/roomroute",
	"internal/leaseconn",
	"internal/tunnel",
	"internal/lend",
	"internal/screen",
	"internal/ioscap",
	"internal/usbmux",
	"internal/wda",
	"internal/upgrade",
}

// upstreamCopy is another module's source kept in this repository. It was as
// free of these rules in the module cache; scripts/check-quic-patch.sh holds
// it to the published module.
const upstreamCopy = "third_party/quic-go"

func isUpstreamCopy(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	return err == nil && filepath.ToSlash(rel) == upstreamCopy
}

var userHomePathRe = regexp.MustCompile(`/(?:Users|home)/[A-Za-z0-9._-]+`)

func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	return root
}

type file struct {
	rel     string // slash path of the file's directory, relative to root
	path    string
	fset    *token.FileSet
	ast     *ast.File
	imports map[string]string
}

func sources(t *testing.T, root string) []file {
	t.Helper()
	var out []file
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".")) || isUpstreamCopy(root, p) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(p))
		imports := map[string]string{}
		for _, im := range f.Imports {
			path, _ := strconv.Unquote(im.Path.Value)
			name := path[strings.LastIndex(path, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
			}
			imports[name] = path
		}
		out = append(out, file{rel: filepath.ToSlash(rel), path: p, fset: fset, ast: f, imports: imports})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func qualified(f file, n ast.Node) (path, name string, ok bool) {
	sel, isSel := n.(*ast.SelectorExpr)
	if !isSel {
		return "", "", false
	}
	id, isIdent := sel.X.(*ast.Ident)
	if !isIdent {
		return "", "", false
	}
	path, ok = f.imports[id.Name]
	return path, sel.Sel.Name, ok
}

func builtinPrint(f file, n ast.Node) (string, bool) {
	call, isCall := n.(*ast.CallExpr)
	if !isCall {
		return "", false
	}
	id, isIdent := call.Fun.(*ast.Ident)
	if !isIdent || (id.Name != "print" && id.Name != "println") {
		return "", false
	}
	for _, d := range f.ast.Decls {
		if fn, isFn := d.(*ast.FuncDecl); isFn && fn.Recv == nil && fn.Name.Name == id.Name {
			return "", false
		}
	}
	return id.Name, true
}

func dotImports(f file, guarded map[string]bool) []string {
	var bad []string
	for _, im := range f.ast.Imports {
		if im.Name == nil || im.Name.Name != "." {
			continue
		}
		p, _ := strconv.Unquote(im.Path.Value)
		if guarded[p] {
			bad = append(bad, f.fset.Position(im.Pos()).String()+" dot import "+p)
		}
	}
	return bad
}

func stdoutViolations(t *testing.T, root string) []string {
	guardedDot := map[string]bool{
		"fmt":                   true,
		"log":                   true,
		"os":                    true,
		"syscall":               true,
		"golang.org/x/sys/unix": true,
	}
	var bad []string
	for _, f := range sources(t, root) {
		bad = append(bad, dotImports(f, guardedDot)...)
		isEnvelopePkg := f.rel == stdoutOwner
		inspectNode := func(n ast.Node, inProcessFunc bool) {
			if name, ok := builtinPrint(f, n); ok {
				bad = append(bad, f.fset.Position(n.Pos()).String()+" builtin "+name)
				return
			}
			path, name, ok := qualified(f, n)
			if !ok {
				return
			}
			allowStreams := isEnvelopePkg && inProcessFunc
			var hit bool
			switch path {
			case "fmt":
				hit = strings.HasPrefix(name, "Print")
			case "log":
				hit = strings.HasPrefix(name, "Print") || strings.HasPrefix(name, "Fatal") || strings.HasPrefix(name, "Panic")
			case "os":
				hit = !allowStreams && (name == "Stdout" || name == "Stderr" || name == "Stdin" || name == "NewFile")
			case "syscall", "golang.org/x/sys/unix":
				hit = !allowStreams && (name == "Stdout" || name == "Stderr" || name == "Stdin")
			}
			if hit {
				bad = append(bad, f.fset.Position(n.Pos()).String()+" "+path+"."+name)
			}
		}
		for _, decl := range f.ast.Decls {
			inProcess := false
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "Process" {
				inProcess = true
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if n != nil {
					inspectNode(n, inProcess)
				}
				return true
			})
		}
	}
	sort.Strings(bad)
	return bad
}

func execViolations(t *testing.T, root string) []string {
	guardedDot := map[string]bool{
		"os":                    true,
		"os/exec":               true,
		"syscall":               true,
		"golang.org/x/sys/unix": true,
	}
	var bad []string
	for _, f := range sources(t, root) {
		if execOwners[f.rel] {
			continue
		}
		bad = append(bad, dotImports(f, guardedDot)...)
		for _, im := range f.ast.Imports {
			if p, _ := strconv.Unquote(im.Path.Value); p == "os/exec" {
				bad = append(bad, f.fset.Position(im.Pos()).String()+" imports os/exec")
			}
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			path, name, ok := qualified(f, n)
			if !ok {
				return true
			}
			switch {
			case path == "os" && name == "StartProcess",
				(path == "syscall" || path == "golang.org/x/sys/unix") && (name == "Exec" || name == "ForkExec" || name == "StartProcess"):
				bad = append(bad, f.fset.Position(n.Pos()).String()+" "+path+"."+name)
			}
			return true
		})
	}
	sort.Strings(bad)
	return bad
}

func envViolations(t *testing.T, root string) []string {
	guardedDot := map[string]bool{"os": true}
	var bad []string
	for _, f := range sources(t, root) {
		if f.rel == envOwner {
			continue
		}
		bad = append(bad, dotImports(f, guardedDot)...)
		ast.Inspect(f.ast, func(n ast.Node) bool {
			path, name, ok := qualified(f, n)
			if !ok {
				return true
			}
			if path == "os" && (name == "Getenv" || name == "LookupEnv" || name == "Environ" || name == "UserHomeDir" || name == "Getwd") {
				bad = append(bad, f.fset.Position(n.Pos()).String()+" os."+name)
			}
			return true
		})
	}
	sort.Strings(bad)
	return bad
}

func homePathViolations(t *testing.T, root string) []string {
	var bad []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (name == "bin" || name == "vendor" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(p)
		if (ext != ".go" && ext != ".md") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if m := userHomePathRe.Find(data); m != nil {
			rel, _ := filepath.Rel(root, p)
			bad = append(bad, filepath.ToSlash(rel)+": contains "+string(m))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(bad)
	return bad
}

func TestStdoutSingleWriter(t *testing.T) {
	if bad := stdoutViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("direct output outside envelope.Write:\n%s", strings.Join(bad, "\n"))
	}
}

func TestStdoutSingleWriterCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"cmd/x/main.go":                "package main\nimport \"os\"\nfunc main() { os.Stdout.WriteString(\"x\") }\n",
		"internal/a/a.go":              "package a\nimport \"fmt\"\nfunc A() { fmt.Println(\"x\") }\n",
		"internal/b/b.go":              "package b\nfunc B() { println(\"x\") }\n",
		"internal/c/c.go":              "package c\nimport o \"os\"\nvar W = o.Stderr\n",
		"internal/d/d.go":              "package d\nimport \"log\"\nfunc D() { log.Printf(\"x\") }\n",
		"internal/e/e.go":              "package e\nimport \"os\"\nvar F = os.NewFile(1, \"stdout\")\n",
		"internal/f/f.go":              "package f\nfunc F() { print(1) }\n",
		"internal/dot/dot.go":          "package dot\nimport . \"fmt\"\nfunc D() { Println(\"x\") }\n",
		"internal/envelope/bad.go":     "package envelope\nimport \"os\"\nfunc Leak() { _, _ = os.Stdout.WriteString(\"x\") }\n",
		"internal/envelope/process.go": "package envelope\nimport \"os\"\nfunc Process() any { return os.Stdout }\n",
		"internal/g/g_test.go":         "package g\nimport \"fmt\"\nfunc T() { fmt.Println() }\n",
		"internal/h/h.go":              "package h\nfunc println(string) {}\nfunc H() { println(\"mine\") }\n",
	})
	bad := stdoutViolations(t, root)
	for _, want := range []string{
		"cmd/x/main.go",
		"internal/a/a.go",
		"internal/b/b.go",
		"internal/c/c.go",
		"internal/d/d.go",
		"internal/e/e.go",
		"internal/f/f.go",
		"internal/dot/dot.go",
		"internal/envelope/bad.go",
	} {
		if !containsFile(bad, want) {
			t.Errorf("planted violation in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	for _, clean := range []string{"internal/envelope/process.go", "internal/g/g_test.go", "internal/h/h.go"} {
		if containsFile(bad, clean) {
			t.Errorf("%s is allowed but was flagged", clean)
		}
	}
}

func TestExecChokePoint(t *testing.T) {
	if bad := execViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("process start outside allowed exec owners:\n%s", strings.Join(bad, "\n"))
	}
}

func TestExecChokePointCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/a/a.go":        "package a\nimport \"os/exec\"\nvar C = exec.Command(\"adb\")\n",
		"internal/b/b.go":        "package b\nimport x \"os/exec\"\nvar C = x.Command(\"/bin/sh\")\n",
		"internal/c/c.go":        "package c\nimport \"syscall\"\nfunc C() { _ = syscall.Exec(\"/bin/sh\", nil, nil) }\n",
		"internal/d/d.go":        "package d\nimport \"os\"\nfunc D() { _, _ = os.StartProcess(\"adb\", nil, nil) }\n",
		"internal/adb/ok.go":     "package adb\nimport \"os/exec\"\nvar C = exec.Command(\"adb\")\n",
		"internal/ios/ok.go":     "package ios\nimport \"os/exec\"\nvar C = exec.Command(\"xcrun\")\n",
		"internal/proc/ok.go":    "package proc\nimport \"os/exec\"\nvar C = exec.Command(\"ps\")\n",
		"internal/execrun/ok.go": "package execrun\nimport \"os/exec\"\nvar C = exec.Command(\"true\")\n",
		"internal/e/e_test.go":   "package e\nimport \"os/exec\"\nvar C = exec.Command(\"adb\")\n",
	})
	bad := execViolations(t, root)
	for _, want := range []string{"internal/a/a.go", "internal/b/b.go", "internal/c/c.go", "internal/d/d.go"} {
		if !containsFile(bad, want) {
			t.Errorf("planted exec in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	for _, clean := range []string{"internal/adb/ok.go", "internal/ios/ok.go", "internal/proc/ok.go", "internal/execrun/ok.go", "internal/e/e_test.go"} {
		if containsFile(bad, clean) {
			t.Errorf("%s is allowed but was flagged", clean)
		}
	}
}

func TestEnvChokePoint(t *testing.T) {
	if bad := envViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("direct env read outside internal/cli:\n%s", strings.Join(bad, "\n"))
	}
}

func TestEnvChokePointCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/a/a.go":    "package a\nimport \"os\"\nvar X = os.Getenv(\"HOME\")\n",
		"internal/b/b.go":    "package b\nimport o \"os\"\nvar X = o.Environ()\n",
		"internal/cli/ok.go": "package cli\nimport \"os\"\nvar X = os.Getenv(\"HOME\")\n",

		// The copy of upstream quic-go is exempt, anything beside it is not.
		"third_party/quic-go/ok.go": "package quic\nimport \"os\"\nvar X = os.Getenv(\"QLOGDIR\")\n",
		"third_party/other/bad.go":  "package other\nimport \"os\"\nvar X = os.Getenv(\"HOME\")\n",
	})
	bad := envViolations(t, root)
	if containsFile(bad, "third_party/quic-go/ok.go") {
		t.Errorf("the upstream copy was flagged")
	}
	for _, want := range []string{"internal/a/a.go", "internal/b/b.go", "third_party/other/bad.go"} {
		if !containsFile(bad, want) {
			t.Errorf("planted env read in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	if containsFile(bad, "internal/cli/ok.go") {
		t.Errorf("internal/cli/ok.go is allowed but was flagged")
	}
}

func TestNoHardcodedUserHomePaths(t *testing.T) {
	if bad := homePathViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("hardcoded user home path found:\n%s", strings.Join(bad, "\n"))
	}
}

func TestNoHardcodedUserHomePathsCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/a/a.go": "package a\nconst p = \"/Users/alice/sdk\"\n",
		"internal/b/b.md": "use /home/bob/bin\n",
		"internal/c/c.go": "package c\nconst p = \"~/Library/Android/sdk\"\n",
	})
	bad := homePathViolations(t, root)
	for _, want := range []string{"internal/a/a.go", "internal/b/b.md"} {
		found := false
		for _, line := range bad {
			if strings.HasPrefix(line, want+":") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("planted home path in %s not caught; got: %v", want, bad)
		}
	}
	for _, line := range bad {
		if strings.HasPrefix(line, "internal/c/c.go:") {
			t.Errorf("clean tilde path was flagged: %s", line)
		}
	}
}

func transitiveExecViolations(t *testing.T, root string, startPkgs []string) []string {
	t.Helper()
	allFiles := sources(t, root)
	pkgFiles := map[string][]file{}
	pkgDeps := map[string]map[string]bool{}
	for _, f := range allFiles {
		pkgFiles[f.rel] = append(pkgFiles[f.rel], f)
		if pkgDeps[f.rel] == nil {
			pkgDeps[f.rel] = map[string]bool{}
		}
		for _, im := range f.ast.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			pkgDeps[f.rel][p] = true
		}
	}

	var bad []string
	visited := map[string]bool{}
	queue := make([]string, 0, len(startPkgs))
	for _, pkg := range startPkgs {
		if len(pkgFiles[pkg]) == 0 {
			bad = append(bad, pkg+": required package has no non-test Go source files")
			continue
		}
		visited[pkg] = true
		queue = append(queue, pkg)
	}

	modPrefix := module + "/"
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if execOwners[cur] {
			bad = append(bad, cur+": reachable exec-owner package from adapter/bridge")
		}
		for _, f := range pkgFiles[cur] {
			bad = append(bad, dotImports(f, map[string]bool{
				"os":                    true,
				"os/exec":               true,
				"syscall":               true,
				"golang.org/x/sys/unix": true,
			})...)
			for _, im := range f.ast.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				if p == "os/exec" {
					bad = append(bad, f.fset.Position(im.Pos()).String()+" reachable package "+cur+" imports os/exec")
				}
				if strings.HasPrefix(p, modPrefix) {
					depRel := strings.TrimPrefix(p, modPrefix)
					if !visited[depRel] {
						visited[depRel] = true
						queue = append(queue, depRel)
					}
				}
			}
			ast.Inspect(f.ast, func(n ast.Node) bool {
				path, name, ok := qualified(f, n)
				if !ok {
					return true
				}
				switch {
				case path == "os" && name == "StartProcess",
					(path == "syscall" || path == "golang.org/x/sys/unix") && (name == "Exec" || name == "ForkExec" || name == "StartProcess"):
					bad = append(bad, f.fset.Position(n.Pos()).String()+" reachable package "+cur+" calls "+path+"."+name)
				}
				return true
			})
		}
	}
	sort.Strings(bad)
	return bad
}

func bridgeTCPListenViolations(t *testing.T, root string, startPkgs []string) []string {
	t.Helper()
	allFiles := sources(t, root)
	pkgFiles := map[string][]file{}
	for _, f := range allFiles {
		pkgFiles[f.rel] = append(pkgFiles[f.rel], f)
	}
	var bad []string
	visited := map[string]bool{}
	queue := make([]string, 0, len(startPkgs))
	for _, p := range startPkgs {
		if len(pkgFiles[p]) == 0 {
			bad = append(bad, p+": required package has no non-test Go source files")
			continue
		}
		visited[p] = true
		queue = append(queue, p)
	}
	modPrefix := module + "/"
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, f := range pkgFiles[cur] {
			for _, im := range f.ast.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				if strings.HasPrefix(p, modPrefix) {
					depRel := strings.TrimPrefix(p, modPrefix)
					if !visited[depRel] {
						visited[depRel] = true
						queue = append(queue, depRel)
					}
				}
			}
			bad = append(bad, dotImports(f, map[string]bool{"net": true, "net/http": true})...)
			ast.Inspect(f.ast, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				// Check qualified calls like net.Listen, net.ListenTCP, http.ListenAndServe.
				if path, name, isQual := qualified(f, call.Fun); isQual {
					switch {
					case path == "net" && (name == "ListenTCP" || name == "ListenUDP" || name == "ListenIP" || name == "ListenPacket" || name == "ListenMulticastUDP"):
						bad = append(bad, f.fset.Position(call.Pos()).String()+" "+path+"."+name+" forbidden in "+f.rel)
					case path == "net" && name == "Listen":
						if !isUnixLiteralArg(call.Args, 0) {
							bad = append(bad, f.fset.Position(call.Pos()).String()+" net.Listen with non-\"unix\" network forbidden in "+f.rel)
						}
					case path == "net/http" && (name == "ListenAndServe" || name == "ListenAndServeTLS" || name == "Serve" || name == "ServeTLS"):
						bad = append(bad, f.fset.Position(call.Pos()).String()+" "+path+"."+name+" forbidden in "+f.rel)
					}
					return true
				}
				// Check method calls such as (&net.ListenConfig{}).Listen(ctx, network, addr) or ListenPacket.
				if sel, isSel := call.Fun.(*ast.SelectorExpr); isSel {
					switch sel.Sel.Name {
					case "Listen":
						if len(call.Args) == 3 && !isUnixLiteralArg(call.Args, 1) {
							bad = append(bad, f.fset.Position(call.Pos()).String()+" ListenConfig.Listen with non-\"unix\" network forbidden in "+f.rel)
						}
					case "ListenPacket", "ListenAndServe", "ListenAndServeTLS":
						bad = append(bad, f.fset.Position(call.Pos()).String()+" ."+sel.Sel.Name+" forbidden in "+f.rel)
					}
				}
				return true
			})
		}
	}
	sort.Strings(bad)
	return bad
}

func isUnixLiteralArg(args []ast.Expr, idx int) bool {
	if idx >= len(args) {
		return false
	}
	lit, ok := args[idx].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	val, err := strconv.Unquote(lit.Value)
	return err == nil && val == "unix"
}

func TestNoExecReachableFromAdapterOrBridge(t *testing.T) {
	root := moduleRoot(t)
	if bad := transitiveExecViolations(t, root, noExecRoots); len(bad) > 0 {
		t.Fatalf("os/exec or process execution reachable from adapter/bridge:\n%s", strings.Join(bad, "\n"))
	}
	// Also verify the full compiler dependency closure (including stdlib and
	// third-party packages) via `go list -f '{{join .Deps "\n"}}'` (S5).
	for _, rel := range noExecRoots {
		pkg := module + "/" + rel
		cmd := exec.Command("go", "list", "-f", `{{join .Deps "\n"}}`, pkg)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list deps for %s failed: %v\n%s", pkg, err, string(out))
		}
		for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if strings.TrimSpace(dep) == "os/exec" {
				t.Fatalf("compiler dependency closure of %s reaches os/exec", pkg)
			}
		}
	}
}

func TestNoExecReachableFromAdapterOrBridgeCatchesPlantedViolations(t *testing.T) {
	// Direct import in bridge, transitive import via helper, transitive import
	// of exec-owner internal/adb, and syscall.ForkExec via helper.
	root := plantModule(t, map[string]string{
		"internal/adbproto/ok.go":       "package adbproto\nconst V = 1\n",
		"internal/adbbridge/bridge.go":  "package adbbridge\nimport (\n\t_ \"" + module + "/internal/helper\"\n\t_ \"" + module + "/internal/adb\"\n)\n",
		"internal/helper/helper.go":     "package helper\nimport (\n\t\"os/exec\"\n\t\"syscall\"\n)\nvar C = exec.Command(\"adb\")\nfunc F() { _, _ = syscall.ForkExec(\"/bin/sh\", nil, nil) }\n",
		"internal/adb/adb.go":           "package adb\nimport \"os/exec\"\nvar C = exec.Command(\"adb\")\n",
		"internal/adbadapter/direct.go": "package adbadapter\nimport \"os/exec\"\nvar C = exec.Command(\"adb\")\n",
	})
	bad := transitiveExecViolations(t, root, []string{"internal/adbproto", "internal/adbbridge", "internal/adbadapter"})
	for _, wantSub := range []string{
		"internal/helper/helper.go:",
		"internal/adbadapter/direct.go:",
		"internal/adb: reachable exec-owner",
		"syscall.ForkExec",
	} {
		found := false
		for _, line := range bad {
			if strings.Contains(filepath.ToSlash(line), wantSub) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("planted violation %q not caught; got:\n%s", wantSub, strings.Join(bad, "\n"))
		}
	}

	// Clean transitive module passes.
	cleanRoot := plantModule(t, map[string]string{
		"internal/adbproto/ok.go":      "package adbproto\nconst V = 1\n",
		"internal/adbbridge/bridge.go": "package adbbridge\nimport _ \"" + module + "/internal/adbproto\"\n",
	})
	if got := transitiveExecViolations(t, cleanRoot, []string{"internal/adbproto", "internal/adbbridge"}); len(got) > 0 {
		t.Errorf("clean module flagged unexpectedly:\n%s", strings.Join(got, "\n"))
	}
}

func TestBridgeNeverBindsTCP(t *testing.T) {
	if bad := bridgeTCPListenViolations(t, moduleRoot(t), noTCPListenPkgs); len(bad) > 0 {
		t.Fatalf("TCP/UDP/HTTP listener forbidden in host bridge:\n%s", strings.Join(bad, "\n"))
	}
}

func TestBridgeNeverBindsTCPCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/adbbridge/bad1.go":      "package adbbridge\nimport \"net\"\nfunc A() { _, _ = net.Listen(\"tcp\", \"127.0.0.1:0\") }\n",
		"internal/adbbridge/bad2.go":      "package adbbridge\nimport \"net\"\nfunc B(k string) { _, _ = net.Listen(k, \"/tmp/x\") }\n",
		"internal/adbbridge/bad3.go":      "package adbbridge\nimport \"net\"\nfunc C() { _, _ = net.ListenTCP(\"tcp\", nil) }\n",
		"internal/adbbridge/bad4.go":      "package adbbridge\nimport \"net/http\"\nfunc D() { _ = http.ListenAndServe(\":0\", nil) }\n",
		"internal/adbbridge/bad5.go":      "package adbbridge\nimport (\n\t\"context\"\n\t\"net\"\n)\nfunc E() { var lc net.ListenConfig; _, _ = lc.Listen(context.Background(), \"tcp\", \":0\") }\n",
		"internal/adbbridge/indirect.go":  "package adbbridge\nimport _ \"" + module + "/internal/tcphelper\"\n",
		"internal/tcphelper/tcphelper.go": "package tcphelper\nimport \"net\"\nfunc T() { _, _ = net.Listen(\"tcp\", \"127.0.0.1:0\") }\n",
		"internal/adbbridge/ok.go":        "package adbbridge\nimport \"net\"\nfunc OK() { _, _ = net.Listen(\"unix\", \"/tmp/a.sock\") }\n",
	})
	bad := bridgeTCPListenViolations(t, root, []string{"internal/adbbridge"})
	for _, want := range []string{
		"internal/adbbridge/bad1.go",
		"internal/adbbridge/bad2.go",
		"internal/adbbridge/bad3.go",
		"internal/adbbridge/bad4.go",
		"internal/adbbridge/bad5.go",
		"internal/tcphelper/tcphelper.go",
	} {
		if !containsFile(bad, want) {
			t.Errorf("planted TCP listener in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	if containsFile(bad, "internal/adbbridge/ok.go") {
		t.Errorf("clean AF_UNIX net.Listen(\"unix\", ...) was flagged")
	}
}

// TestNoRetiredPoolOrTailscaleDeps enforces Goal 01's clean retirement of
// remote Pool packages and Tailscale/WireGuard/gvisor dependencies from the
// binary's dependency closure.
func TestNoRetiredPoolOrTailscaleDeps(t *testing.T) {
	root := moduleRoot(t)
	for _, retired := range []string{"internal/tsnetdirect", "internal/isolation", "internal/provider"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(retired))); !os.IsNotExist(err) {
			t.Fatalf("retired package %s still exists", retired)
		}
	}
	cmd := exec.Command("go", "list", "-deps", "./cmd/device-slot")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps ./cmd/device-slot failed: %v\n%s", err, string(out))
	}
	for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		d := strings.TrimSpace(dep)
		for _, badPrefix := range []string{"tailscale.com", "github.com/tailscale/", "gvisor.dev/", "golang.zx2c4.com/", "github.com/hashicorp/yamux"} {
			if d == badPrefix || strings.HasPrefix(d, badPrefix) {
				t.Fatalf("forbidden dependency %q remains in ./cmd/device-slot closure", d)
			}
		}
	}
}

func isStringLiteralArg(args []ast.Expr, idx int, want string) bool {
	if idx >= len(args) {
		return false
	}
	lit, ok := args[idx].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	val, err := strconv.Unquote(lit.Value)
	return err == nil && val == want
}

// loopbackUIPkgs are the ephemeral loopback browser UI packages: each binds
// only literal tcp4 127.0.0.1:0, is imported only by internal/cli, is
// unreachable from listener-banned closures, and never imports ADB, tunnel,
// or screen session packages.
var loopbackUIPkgs = []string{"internal/lendui", "internal/screenui"}

func lendUIHardeningViolations(t *testing.T, root string) []string {
	t.Helper()
	return loopbackUIHardeningViolations(t, root, loopbackUIPkgs)
}

func loopbackUIHardeningViolations(t *testing.T, root string, uiPkgs []string) []string {
	t.Helper()
	allFiles := sources(t, root)
	pkgFiles := map[string][]file{}
	for _, f := range allFiles {
		pkgFiles[f.rel] = append(pkgFiles[f.rel], f)
	}

	var bad []string
	for _, uiPkg := range uiPkgs {
		bad = append(bad, loopbackUIPackageViolations(allFiles, pkgFiles, uiPkg)...)
	}
	bad = append(bad, cliListenerViolations(pkgFiles)...)
	sort.Strings(bad)
	return bad
}

// loopbackUIPackageViolations applies Rules A-C to one loopback UI package.
func loopbackUIPackageViolations(allFiles []file, pkgFiles map[string][]file, uiPkg string) []string {
	var bad []string
	if len(pkgFiles[uiPkg]) == 0 {
		bad = append(bad, uiPkg+": required package has no non-test Go source files")
	}

	lendUIImport := module + "/" + uiPkg
	forbiddenLendUIImports := map[string]bool{
		module + "/internal/adb":        true,
		module + "/internal/adbproto":   true,
		module + "/internal/adbbridge":  true,
		module + "/internal/adbadapter": true,
		module + "/internal/tunnel":     true,
		module + "/internal/screen":     true,
		"net/http/httputil":             true,
	}

	// Rule A: the UI package may be imported ONLY by internal/cli.
	for _, f := range allFiles {
		if f.rel == "internal/cli" || f.rel == uiPkg {
			continue
		}
		for _, im := range f.ast.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if p == lendUIImport {
				bad = append(bad, f.fset.Position(im.Pos()).String()+" "+uiPkg+" may only be imported by internal/cli (found in "+f.rel+")")
			}
		}
	}

	// Rule B: the UI package must be transitively unreachable from listener-banned closures.
	visited := map[string]bool{}
	var queue []string
	for _, p := range noTCPListenPkgs {
		if len(pkgFiles[p]) == 0 {
			continue
		}
		visited[p] = true
		queue = append(queue, p)
	}
	modPrefix := module + "/"
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == uiPkg {
			bad = append(bad, uiPkg+": reachable from listener-banned package closure")
		}
		for _, f := range pkgFiles[cur] {
			for _, im := range f.ast.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				if strings.HasPrefix(p, modPrefix) {
					depRel := strings.TrimPrefix(p, modPrefix)
					if !visited[depRel] {
						visited[depRel] = true
						queue = append(queue, depRel)
					}
				}
			}
		}
	}

	// Rule C: inside the UI package, bind ONLY literal tcp4 127.0.0.1:0 and
	// never import ADB, tunnel, screen, or reverse-proxy packages. Reject both
	// direct calls and function/method values or ListenConfig references
	// outside the permitted literal net.Listen("tcp4", "127.0.0.1:0") call
	// position (S2).
	for _, f := range pkgFiles[uiPkg] {
		bad = append(bad, dotImports(f, map[string]bool{"net": true, "net/http": true})...)
		for _, im := range f.ast.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if forbiddenLendUIImports[p] {
				bad = append(bad, f.fset.Position(im.Pos()).String()+" forbidden import "+p+" in "+uiPkg)
			}
		}
		permittedNetListen := map[*ast.SelectorExpr]bool{}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if path, name, isQual := qualified(f, sel); isQual && path == "net" && name == "Listen" {
				if isStringLiteralArg(call.Args, 0, "tcp4") && isStringLiteralArg(call.Args, 1, "127.0.0.1:0") {
					permittedNetListen[sel] = true
				}
			}
			return true
		})
		ast.Inspect(f.ast, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if path, name, isQual := qualified(f, sel); isQual {
				switch {
				case path == "net" && (name == "ListenTCP" || name == "ListenUDP" || name == "ListenIP" || name == "ListenPacket" || name == "ListenMulticastUDP" || name == "ListenUnix" || name == "ListenUnixgram" || name == "ListenConfig" || name == "FileListener" || name == "FilePacketConn"):
					bad = append(bad, f.fset.Position(sel.Pos()).String()+" "+path+"."+name+" forbidden in "+uiPkg)
				case path == "net" && name == "Listen" && !permittedNetListen[sel]:
					bad = append(bad, f.fset.Position(sel.Pos()).String()+" net.Listen in "+uiPkg+" must only be called directly with literal \"tcp4\", \"127.0.0.1:0\"")
				case path == "net/http" && (name == "ListenAndServe" || name == "ListenAndServeTLS" || name == "Serve" || name == "ServeTLS"):
					bad = append(bad, f.fset.Position(sel.Pos()).String()+" "+path+"."+name+" forbidden in "+uiPkg)
				}
				return true
			}
			switch sel.Sel.Name {
			case "Listen", "ListenPacket", "ListenAndServe", "ListenAndServeTLS", "ServeTLS":
				bad = append(bad, f.fset.Position(sel.Pos()).String()+" ."+sel.Sel.Name+" forbidden in "+uiPkg)
			}
			return true
		})
	}
	return bad
}

// cliListenerViolations applies Rule D to internal/cli.
func cliListenerViolations(pkgFiles map[string][]file) []string {
	var bad []string
	// Rule D: across the entire internal/cli package (regardless of filename),
	// no TCP/UDP/HTTP listener or server reference (including function values,
	// method values, method expressions, and ListenConfig/http.Server types)
	// may appear except inside the single existing broker server entry point
	// (`runBrokerServe` in internal/cli/remote.go) and direct AF_UNIX
	// `net.Listen("unix", ...)` calls. This proves the lend worker serves HTTP
	// exclusively through internal/lendui and `screen ui` exclusively through
	// internal/screenui (S2).
	for _, f := range pkgFiles["internal/cli"] {
		bad = append(bad, dotImports(f, map[string]bool{"net": true, "net/http": true})...)
		isRemoteFile := filepath.Base(f.path) == "remote.go"
		for _, decl := range f.ast.Decls {
			if isRemoteFile {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "runBrokerServe" {
					continue
				}
			}
			permittedUnixListen := map[*ast.SelectorExpr]bool{}
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if path, name, isQual := qualified(f, sel); isQual && path == "net" && name == "Listen" && isUnixLiteralArg(call.Args, 0) {
					permittedUnixListen[sel] = true
				}
				return true
			})
			ast.Inspect(decl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if path, name, isQual := qualified(f, sel); isQual {
					switch {
					case path == "net" && (name == "ListenTCP" || name == "ListenUDP" || name == "ListenIP" || name == "ListenPacket" || name == "ListenMulticastUDP" || name == "ListenConfig" || name == "FileListener" || name == "FilePacketConn"):
						bad = append(bad, f.fset.Position(sel.Pos()).String()+" "+path+"."+name+" forbidden in internal/cli")
					case path == "net" && name == "Listen" && !permittedUnixListen[sel]:
						bad = append(bad, f.fset.Position(sel.Pos()).String()+" net.Listen outside direct \"unix\" call forbidden in internal/cli")
					case path == "net/http" && (name == "Server" || name == "ListenAndServe" || name == "ListenAndServeTLS" || name == "Serve" || name == "ServeTLS"):
						bad = append(bad, f.fset.Position(sel.Pos()).String()+" "+path+"."+name+" forbidden in internal/cli (serve HTTP only from internal/lendui, internal/screenui, or broker serve)")
					}
					return true
				}
				switch sel.Sel.Name {
				case "Listen", "ListenPacket", "ListenAndServe", "ListenAndServeTLS", "Serve", "ServeTLS":
					bad = append(bad, f.fset.Position(sel.Pos()).String()+" ."+sel.Sel.Name+" forbidden in internal/cli")
				}
				return true
			})
		}
	}

	sort.Strings(bad)
	return bad
}

func TestLendUIHardening(t *testing.T) {
	if bad := lendUIHardeningViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("loopback UI (internal/lendui, internal/screenui) security boundary violation:\n%s", strings.Join(bad, "\n"))
	}
}

func TestLendUIHardeningCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/lendui/bad1.go":       "package lendui\nimport \"net\"\nfunc A() { _, _ = net.Listen(\"tcp\", \"127.0.0.1:0\") }\n",
		"internal/lendui/bad2.go":       "package lendui\nimport \"net\"\nfunc B() { _, _ = net.Listen(\"tcp4\", \":0\") }\n",
		"internal/lendui/bad3.go":       "package lendui\nimport \"net\"\nfunc C(a string) { _, _ = net.Listen(\"tcp4\", a) }\n",
		"internal/lendui/bad4.go":       "package lendui\nimport \"net/http\"\nfunc D() { _ = http.ListenAndServe(\"127.0.0.1:0\", nil) }\n",
		"internal/lendui/bad5.go":       "package lendui\nimport _ \"net/http/httputil\"\nimport _ \"" + module + "/internal/adbbridge\"\n",
		"internal/lendui/bad6_val.go":   "package lendui\nimport \"net\"\nfunc F() { listen := net.Listen; _, _ = listen(\"tcp\", \"0.0.0.0:0\") }\n",
		"internal/adbbridge/ok.go":      "package adbbridge\nconst X = 1\n",
		"internal/other/bad_import.go":  "package other\nimport _ \"" + module + "/internal/lendui\"\n",
		"internal/lend/reach.go":        "package lend\nimport _ \"" + module + "/internal/other\"\n",
		"internal/cli/lend_bad.go":      "package cli\nimport (\n\t\"net\"\n\t\"net/http\"\n)\nfunc Bad() { _, _ = net.Listen(\"tcp4\", \"127.0.0.1:0\"); _ = &http.Server{} }\n",
		"internal/cli/any_probe.go":     "package cli\nimport (\n\t\"context\"\n\t\"net\"\n)\nfunc Sneaky() { var lc net.ListenConfig; _, _ = lc.Listen(context.Background(), \"tcp4\", \"127.0.0.1:0\") }\n",
		"internal/cli/serve_probe.go":   "package cli\nimport (\n\t\"net\"\n\t\"net/http\"\n)\nfunc SneakyServe(s *http.Server, ln net.Listener) { _ = s.Serve(ln) }\n",
		"internal/cli/funcval_probe.go": "package cli\nimport \"net\"\nfunc FuncVal() { listen := net.Listen; _, _ = listen(\"tcp4\", \"127.0.0.1:0\") }\n",
		"internal/cli/methval_probe.go": "package cli\nimport \"net/http\"\nfunc MethVal(s *http.Server) { fn := s.Serve; _ = fn }\n",
		"internal/cli/lc_val_probe.go":  "package cli\nimport \"net\"\nfunc LCV() { var lc net.ListenConfig; fn := lc.Listen; _ = fn }\n",
		"internal/cli/remote.go":        "package cli\nimport (\n\t\"net\"\n\t\"net/http\"\n)\nfunc runBrokerServe() { ln, _ := net.Listen(\"tcp\", \":0\"); s := &http.Server{}; _ = s.Serve(ln) }\nfunc otherFunc() { _, _ = net.Listen(\"tcp\", \"127.0.0.1:0\") }\n",
		"internal/cli/unix_ok.go":       "package cli\nimport \"net\"\nfunc OKUnix() { _, _ = net.Listen(\"unix\", \"/tmp/a.sock\") }\n",
		"internal/lendui/ok.go":         "package lendui\nimport (\n\t\"net\"\n\t\"net/http\"\n)\nfunc OK(s *http.Server) { ln, _ := net.Listen(\"tcp4\", \"127.0.0.1:0\"); _ = s.Serve(ln) }\n",
		"internal/cli/lend_ok.go":       "package cli\nimport _ \"" + module + "/internal/lendui\"\n",
	})
	bad := lendUIHardeningViolations(t, root)
	for _, want := range []string{
		"internal/lendui/bad1.go",
		"internal/lendui/bad2.go",
		"internal/lendui/bad3.go",
		"internal/lendui/bad4.go",
		"internal/lendui/bad5.go",
		"internal/lendui/bad6_val.go",
		"internal/other/bad_import.go",
		"internal/cli/lend_bad.go",
		"internal/cli/any_probe.go",
		"internal/cli/serve_probe.go",
		"internal/cli/funcval_probe.go",
		"internal/cli/methval_probe.go",
		"internal/cli/lc_val_probe.go",
		"internal/cli/remote.go",
	} {
		if !containsFile(bad, want) {
			t.Errorf("planted violation in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	reachableCaught := false
	for _, line := range bad {
		if strings.Contains(line, "reachable from listener-banned") {
			reachableCaught = true
			break
		}
	}
	if !reachableCaught {
		t.Errorf("planted transitive reachability from listener-banned closure not caught; got:\n%s", strings.Join(bad, "\n"))
	}
	for _, clean := range []string{"internal/lendui/ok.go", "internal/cli/lend_ok.go", "internal/cli/unix_ok.go"} {
		if containsFile(bad, clean) {
			t.Errorf("clean file %s was flagged:\n%s", clean, strings.Join(bad, "\n"))
		}
	}
}

// TestScreenUIHardeningCatchesPlantedViolations proves Rules A-C guard
// internal/screenui exactly as they guard internal/lendui, including its ban
// on importing the screen session package it bridges to.
func TestScreenUIHardeningCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/screenui/bad1.go":        "package screenui\nimport \"net\"\nfunc A() { _, _ = net.Listen(\"tcp\", \"127.0.0.1:0\") }\n",
		"internal/screenui/bad2.go":        "package screenui\nimport \"net\"\nfunc B() { _, _ = net.Listen(\"tcp4\", \"0.0.0.0:0\") }\n",
		"internal/screenui/bad3.go":        "package screenui\nimport \"net/http\"\nfunc C() { _ = http.ListenAndServe(\"127.0.0.1:0\", nil) }\n",
		"internal/screenui/bad4.go":        "package screenui\nimport _ \"" + module + "/internal/screen\"\n",
		"internal/screenui/bad5.go":        "package screenui\nimport \"net\"\nfunc E() { var lc net.ListenConfig; _ = lc }\n",
		"internal/screen/ok.go":            "package screen\nconst X = 1\n",
		"internal/other/bad_import.go":     "package other\nimport _ \"" + module + "/internal/screenui\"\n",
		"internal/lend/reach.go":           "package lend\nimport _ \"" + module + "/internal/other\"\n",
		"internal/screenui/ok.go":          "package screenui\nimport (\n\t\"net\"\n\t\"net/http\"\n)\nfunc OK(s *http.Server) { ln, _ := net.Listen(\"tcp4\", \"127.0.0.1:0\"); _ = s.Serve(ln); _, _ = net.Dial(\"unix\", \"/tmp/s.sock\") }\n",
		"internal/cli/screen_ui_ok.go":     "package cli\nimport _ \"" + module + "/internal/screenui\"\n",
		"internal/lendui/ok.go":            "package lendui\nconst X = 1\n",
		"internal/cli/screen_ui_listen.go": "package cli\nimport \"net\"\nfunc Bad() { _, _ = net.Listen(\"tcp4\", \"127.0.0.1:0\") }\n",
	})
	bad := loopbackUIHardeningViolations(t, root, []string{"internal/screenui"})
	for _, want := range []string{
		"internal/screenui/bad1.go",
		"internal/screenui/bad2.go",
		"internal/screenui/bad3.go",
		"internal/screenui/bad4.go",
		"internal/screenui/bad5.go",
		"internal/other/bad_import.go",
		"internal/cli/screen_ui_listen.go",
	} {
		if !containsFile(bad, want) {
			t.Errorf("planted violation in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	reachable := false
	for _, line := range bad {
		if strings.Contains(line, "internal/screenui: reachable from listener-banned") {
			reachable = true
		}
	}
	if !reachable {
		t.Errorf("planted transitive reachability of internal/screenui not caught; got:\n%s", strings.Join(bad, "\n"))
	}
	for _, clean := range []string{"internal/screenui/ok.go", "internal/cli/screen_ui_ok.go"} {
		if containsFile(bad, clean) {
			t.Errorf("clean file %s was flagged:\n%s", clean, strings.Join(bad, "\n"))
		}
	}
	if missing := loopbackUIHardeningViolations(t, plantModule(t, map[string]string{"internal/cli/x.go": "package cli\n"}), []string{"internal/screenui"}); len(missing) == 0 || !strings.Contains(strings.Join(missing, "\n"), "internal/screenui: required package has no non-test Go source files") {
		t.Errorf("missing internal/screenui package not reported: %v", missing)
	}
}

func plantModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["go.mod"] = "module " + module + "\n"
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func containsFile(lines []string, rel string) bool {
	for _, l := range lines {
		if strings.Contains(filepath.ToSlash(l), "/"+rel+":") {
			return true
		}
	}
	return false
}

// --- Goal 03 internal/p2p architecture boundary (spec §7) ---

func isZeroIntLit(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return false
	}
	v, err := strconv.ParseInt(lit.Value, 0, 64)
	return err == nil && v == 0
}

func isWildcardIPExpr(f file, e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name == "nil"
	case *ast.SelectorExpr:
		if path, name, ok := qualified(f, v); ok && path == "net" && (name == "IPv4zero" || name == "IPv6zero" || name == "IPv6unspecified") {
			return true
		}
	case *ast.CompositeLit:
		// Reject empty or all-zero net.IP{} / net.IP{0, ...} literals.
		if path, name, ok := qualified(f, v.Type); ok && path == "net" && name == "IP" {
			allZero := true
			for _, elt := range v.Elts {
				if !isZeroIntLit(elt) {
					allZero = false
					break
				}
			}
			if allZero {
				return true
			}
		}
	case *ast.CallExpr:
		if id, ok := v.Fun.(*ast.Ident); ok && id.Name == "make" {
			// make([]byte, ...) / make(net.IP, ...) produces an all-zero wildcard IP.
			return true
		}
		if path, name, ok := qualified(f, v.Fun); ok && path == "net" {
			switch name {
			case "IP":
				// Reject conversions like net.IP(nil) or net.IP(make([]byte, 16)).
				if len(v.Args) != 1 || isWildcardIPExpr(f, v.Args[0]) {
					return true
				}
			case "IPv4":
				if len(v.Args) == 4 && isZeroIntLit(v.Args[0]) && isZeroIntLit(v.Args[1]) && isZeroIntLit(v.Args[2]) && isZeroIntLit(v.Args[3]) {
					return true
				}
			case "ParseIP":
				if len(v.Args) >= 1 {
					if lit, ok := v.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						val, err := strconv.Unquote(lit.Value)
						if err != nil {
							return true
						}
						// Do NOT TrimSpace: net.ParseIP(" 2606:4700::1 ") returns nil
						// (wildcard) at runtime!
						addr, perr := netip.ParseAddr(val)
						if perr != nil || addr.Zone() != "" || addr.Unmap().IsUnspecified() {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func isValidEnumeratedUDPAddrArg(f file, expr ast.Expr) (bool, string) {
	u, ok := expr.(*ast.UnaryExpr)
	if !ok || u.Op != token.AND {
		return false, "must pass &net.UDPAddr{IP: <non-wildcard>, Port: 0}"
	}
	cl, ok := u.X.(*ast.CompositeLit)
	if !ok {
		return false, "must pass &net.UDPAddr{IP: <non-wildcard>, Port: 0}"
	}
	if path, name, isQual := qualified(f, cl.Type); !isQual || path != "net" || name != "UDPAddr" {
		return false, "composite literal must be net.UDPAddr"
	}
	var (
		seenIP   bool
		seenPort bool
	)
	for _, elt := range cl.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return false, "net.UDPAddr literal must use keyed fields (IP and Port)"
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			return false, "net.UDPAddr literal field key must be identifier"
		}
		switch key.Name {
		case "IP":
			seenIP = true
			if isWildcardIPExpr(f, kv.Value) {
				return false, "wildcard or nil IP forbidden in net.ListenUDP"
			}
		case "Port":
			seenPort = true
			if !isZeroIntLit(kv.Value) {
				return false, "non-zero or non-literal Port forbidden in net.ListenUDP (must be literal 0)"
			}
		case "Zone":
			return false, "Zone field forbidden in net.ListenUDP (zoned IPv6 disallowed)"
		}
	}
	if !seenIP {
		return false, "omitted IP (wildcard) forbidden in net.ListenUDP"
	}
	if !seenPort {
		return false, "Port must be explicitly set to literal 0 in net.ListenUDP"
	}
	return true, ""
}

func p2pHardeningViolations(t *testing.T, root string) []string {
	t.Helper()
	allFiles := sources(t, root)
	pkgFiles := map[string][]file{}
	for _, f := range allFiles {
		pkgFiles[f.rel] = append(pkgFiles[f.rel], f)
	}

	var bad []string
	if len(pkgFiles["internal/p2p"]) == 0 {
		bad = append(bad, "internal/p2p: required package has no non-test Go source files")
	}

	p2pImport := module + "/internal/p2p"

	// Rule A: internal/p2p may be imported ONLY by internal/cli (composition root).
	for _, f := range allFiles {
		if f.rel == "internal/cli" || f.rel == "internal/p2p" {
			continue
		}
		for _, im := range f.ast.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if p == p2pImport {
				bad = append(bad, f.fset.Position(im.Pos()).String()+" internal/p2p may only be imported by internal/cli (found in "+f.rel+")")
			}
		}
	}

	// Rule B: internal/p2p must be transitively unreachable from listener-banned closures.
	visited := map[string]bool{}
	var queue []string
	for _, p := range noTCPListenPkgs {
		if len(pkgFiles[p]) == 0 {
			continue
		}
		visited[p] = true
		queue = append(queue, p)
	}
	modPrefix := module + "/"
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == "internal/p2p" {
			bad = append(bad, "internal/p2p: reachable from listener-banned package closure")
		}
		for _, f := range pkgFiles[cur] {
			for _, im := range f.ast.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				if strings.HasPrefix(p, modPrefix) {
					depRel := strings.TrimPrefix(p, modPrefix)
					if !visited[depRel] {
						visited[depRel] = true
						queue = append(queue, depRel)
					}
				}
			}
		}
	}

	// Rule C: inside internal/p2p, zero TCP/HTTP/mDNS/generic listeners, and
	// net.ListenUDP may appear in AT MOST ONE factory function, strictly as
	// direct calls `net.ListenUDP("udp4", &net.UDPAddr{IP: <non-wildcard>, Port: 0})`
	// and/or `net.ListenUDP("udp6", &net.UDPAddr{IP: <non-wildcard>, Port: 0})`
	// (at most one per address family, spec §7, D3).
	var firstFactoryDecl ast.Decl
	listenUDPDecls := map[ast.Decl]bool{}
	seenNetLits := map[string]int{}
	for _, f := range pkgFiles["internal/p2p"] {
		bad = append(bad, dotImports(f, map[string]bool{"net": true, "net/http": true})...)
		for _, decl := range f.ast.Decls {
			permittedListenUDP := map[*ast.SelectorExpr]bool{}
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if path, name, isQual := qualified(f, sel); isQual && path == "net" && name == "ListenUDP" {
					if firstFactoryDecl == nil {
						firstFactoryDecl = decl
					}
					listenUDPDecls[decl] = true
					netLit := ""
					if isStringLiteralArg(call.Args, 0, "udp4") {
						netLit = "udp4"
					} else if isStringLiteralArg(call.Args, 0, "udp6") {
						netLit = "udp6"
					}
					if netLit == "" {
						bad = append(bad, f.fset.Position(call.Pos()).String()+" net.ListenUDP in internal/p2p must use literal \"udp4\" or \"udp6\" network")
					} else if len(call.Args) < 2 {
						bad = append(bad, f.fset.Position(call.Pos()).String()+" net.ListenUDP missing local address")
					} else if okAddr, why := isValidEnumeratedUDPAddrArg(f, call.Args[1]); !okAddr {
						bad = append(bad, f.fset.Position(call.Pos()).String()+" net.ListenUDP in internal/p2p: "+why)
					} else {
						permittedListenUDP[sel] = true
					}
					if decl != firstFactoryDecl {
						bad = append(bad, f.fset.Position(call.Pos()).String()+" second net.ListenUDP factory function forbidden in internal/p2p (single factory rule)")
					}
					if netLit != "" {
						seenNetLits[netLit]++
						if seenNetLits[netLit] > 1 {
							bad = append(bad, f.fset.Position(call.Pos()).String()+" duplicate "+netLit+" net.ListenUDP call forbidden in internal/p2p (single factory rule)")
						}
					}
				}
				// Check net.ListenConfig.Listen(ctx, net, addr) or .ListenPacket(...) method calls.
				if _, _, isQual := qualified(f, sel); !isQual {
					switch sel.Sel.Name {
					case "Listen":
						// net.ListenConfig.Listen takes 3 args (ctx, network, addr);
						// quic.Transport.Listen over icePacketConn takes 2 args (tlsConf, quicConf).
						if len(call.Args) == 3 {
							bad = append(bad, f.fset.Position(call.Pos()).String()+" ListenConfig.Listen forbidden in internal/p2p")
						}
					case "ListenPacket", "ListenAndServe", "ListenAndServeTLS", "ServeTLS":
						bad = append(bad, f.fset.Position(call.Pos()).String()+" ."+sel.Sel.Name+" forbidden in internal/p2p")
					}
				}
				return true
			})

			// Permit the transport.Net interface method signature
			// `CreateListenConfig(*net.ListenConfig)` while still inspecting
			// its body and every other declaration in full.
			inspectRoot := ast.Node(decl)
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && fn.Name.Name == "CreateListenConfig" && fn.Body != nil {
				inspectRoot = fn.Body
			}
			ast.Inspect(inspectRoot, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if path, name, isQual := qualified(f, sel); isQual {
					switch {
					case path == "net" && (name == "Listen" || name == "ListenTCP" || name == "ListenIP" || name == "ListenPacket" || name == "ListenMulticastUDP" || name == "ListenUnix" || name == "ListenUnixgram" || name == "ListenConfig" || name == "FileListener" || name == "FilePacketConn"):
						bad = append(bad, f.fset.Position(sel.Pos()).String()+" "+path+"."+name+" forbidden in internal/p2p")
					case path == "net" && name == "ListenUDP" && !permittedListenUDP[sel]:
						bad = append(bad, f.fset.Position(sel.Pos()).String()+" net.ListenUDP must only be called directly in the single permitted factory")
					case path == "net/http" && (name == "ListenAndServe" || name == "ListenAndServeTLS" || name == "Serve" || name == "ServeTLS"):
						bad = append(bad, f.fset.Position(sel.Pos()).String()+" "+path+"."+name+" forbidden in internal/p2p")
					}
				}
				return true
			})
		}
	}
	if len(listenUDPDecls) > 1 {
		bad = append(bad, "internal/p2p: multiple functions invoke net.ListenUDP")
	}

	sort.Strings(bad)
	return bad
}

func TestP2PHardening(t *testing.T) {
	if bad := p2pHardeningViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("internal/p2p security boundary violation:\n%s", strings.Join(bad, "\n"))
	}
}

func TestP2PHardeningCatchesPlantedViolations(t *testing.T) {
	// 1. Alternate importer + reachable from listener-banned package.
	rootImporter := plantModule(t, map[string]string{
		"internal/p2p/ok.go":       "package p2p\nimport \"net\"\nfunc listenOne(ip net.IP) (*net.UDPConn, error) { return net.ListenUDP(\"udp4\", &net.UDPAddr{IP: ip, Port: 0}) }\n",
		"internal/cli/ok.go":       "package cli\nimport _ \"" + module + "/internal/p2p\"\n",
		"internal/lend/bad_imp.go": "package lend\nimport _ \"" + module + "/internal/p2p\"\n",
	})
	badImp := p2pHardeningViolations(t, rootImporter)
	if !containsFile(badImp, "internal/lend/bad_imp.go") {
		t.Errorf("planted alternate importer not caught; got:\n%s", strings.Join(badImp, "\n"))
	}
	if containsFile(badImp, "internal/cli/ok.go") || containsFile(badImp, "internal/p2p/ok.go") {
		t.Errorf("clean files flagged:\n%s", strings.Join(badImp, "\n"))
	}

	// 2. Clean single factory supporting both udp4 and udp6 passes, while a
	// planted second ListenUDP factory (udp4 OR udp6) or duplicate call fails.
	rootCleanDual := plantModule(t, map[string]string{
		"internal/p2p/ok.go": "package p2p\nimport \"net\"\nfunc listenOne(ip net.IP, v6 bool) (*net.UDPConn, error) {\n\tif v6 {\n\t\treturn net.ListenUDP(\"udp6\", &net.UDPAddr{IP: ip, Port: 0})\n\t}\n\treturn net.ListenUDP(\"udp4\", &net.UDPAddr{IP: ip, Port: 0})\n}\n",
		"internal/cli/ok.go": "package cli\nimport _ \"" + module + "/internal/p2p\"\n",
	})
	if badClean := p2pHardeningViolations(t, rootCleanDual); len(badClean) > 0 {
		t.Errorf("clean single dual-stack factory flagged unexpectedly:\n%s", strings.Join(badClean, "\n"))
	}

	rootSecond := plantModule(t, map[string]string{
		"internal/p2p/ok.go":        "package p2p\nimport \"net\"\nfunc f1(ip net.IP) (*net.UDPConn, error) { return net.ListenUDP(\"udp4\", &net.UDPAddr{IP: ip, Port: 0}) }\n",
		"internal/p2p/second.go":    "package p2p\nimport \"net\"\nfunc f2(ip net.IP) (*net.UDPConn, error) { return net.ListenUDP(\"udp4\", &net.UDPAddr{IP: ip, Port: 0}) }\n",
		"internal/p2p/second_v6.go": "package p2p\nimport \"net\"\nfunc f3(ip net.IP) (*net.UDPConn, error) { return net.ListenUDP(\"udp6\", &net.UDPAddr{IP: ip, Port: 0}) }\n",
	})
	badSecond := p2pHardeningViolations(t, rootSecond)
	for _, want := range []string{"internal/p2p/second.go", "internal/p2p/second_v6.go"} {
		if !containsFile(badSecond, want) {
			t.Errorf("planted second ListenUDP factory in %s not caught; got:\n%s", want, strings.Join(badSecond, "\n"))
		}
	}

	rootDupSameFunc := plantModule(t, map[string]string{
		"internal/p2p/dup.go": "package p2p\nimport \"net\"\nfunc f1(ip net.IP) {\n\t_, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: ip, Port: 0})\n\t_, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: ip, Port: 0})\n}\n",
	})
	if badDup := p2pHardeningViolations(t, rootDupSameFunc); !containsFile(badDup, "internal/p2p/dup.go") || !strings.Contains(strings.Join(badDup, "\n"), "duplicate udp6 net.ListenUDP") {
		t.Errorf("planted duplicate udp6 ListenUDP in same function not caught; got:\n%s", strings.Join(badDup, "\n"))
	}

	// Two methods with the SAME name on different receivers in the same file
	// must still be flagged as a second factory function.
	rootSameNameMethods := plantModule(t, map[string]string{
		"internal/p2p/methods.go": "package p2p\nimport \"net\"\ntype a struct{}\ntype b struct{}\nfunc (a) listen(ip net.IP) { _, _ = net.ListenUDP(\"udp4\", &net.UDPAddr{IP: ip, Port: 0}) }\nfunc (b) listen(ip net.IP) { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: ip, Port: 0}) }\n",
	})
	if badMeth := p2pHardeningViolations(t, rootSameNameMethods); !strings.Contains(strings.Join(badMeth, "\n"), "second net.ListenUDP factory function forbidden") {
		t.Errorf("planted same-name methods on two receivers not caught as second factory; got:\n%s", strings.Join(badMeth, "\n"))
	}

	// 3. Non-zero port, non-literal port, generic "udp" network, and zoned udp6
	// — each in its OWN isolated module asserting the specific diagnostic so
	// duplicate/second-factory diagnostics can never mask arg checks.
	for _, tc := range []struct {
		name    string
		src     string
		wantMsg string
	}{
		{
			name:    "bad_port_udp4",
			src:     "package p2p\nimport \"net\"\nfunc f1(ip net.IP) { _, _ = net.ListenUDP(\"udp4\", &net.UDPAddr{IP: ip, Port: 5353}) }\n",
			wantMsg: "non-zero or non-literal Port forbidden",
		},
		{
			name:    "bad_port_var",
			src:     "package p2p\nimport \"net\"\nfunc f2(ip net.IP, p int) { _, _ = net.ListenUDP(\"udp4\", &net.UDPAddr{IP: ip, Port: p}) }\n",
			wantMsg: "non-zero or non-literal Port forbidden",
		},
		{
			name:    "bad_port_udp6",
			src:     "package p2p\nimport \"net\"\nfunc f3(ip net.IP) { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: ip, Port: 5353}) }\n",
			wantMsg: "non-zero or non-literal Port forbidden",
		},
		{
			name:    "bad_generic_udp",
			src:     "package p2p\nimport \"net\"\nfunc f4(ip net.IP) { _, _ = net.ListenUDP(\"udp\", &net.UDPAddr{IP: ip, Port: 0}) }\n",
			wantMsg: "must use literal \"udp4\" or \"udp6\" network",
		},
		{
			name:    "bad_zone_udp6",
			src:     "package p2p\nimport \"net\"\nfunc f5(ip net.IP) { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: ip, Port: 0, Zone: \"en0\"}) }\n",
			wantMsg: "Zone field forbidden",
		},
	} {
		t.Run("isolated_"+tc.name, func(t *testing.T) {
			root := plantModule(t, map[string]string{"internal/p2p/bad.go": tc.src})
			bad := p2pHardeningViolations(t, root)
			joined := strings.Join(bad, "\n")
			if !strings.Contains(joined, tc.wantMsg) {
				t.Errorf("planted %s did not trigger %q; got:\n%s", tc.name, tc.wantMsg, joined)
			}
		})
	}

	// 4. Wildcard addresses (IPv4 AND IPv6) — each in its OWN isolated module
	// asserting the specific wildcard/nil diagnostic.
	for _, tc := range []struct {
		name    string
		src     string
		wantMsg string
	}{
		{"udp4_nil_addr", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp4\", nil) }\n", "must pass &net.UDPAddr"},
		{"udp4_ipv4zero", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp4\", &net.UDPAddr{IP: net.IPv4zero, Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp4_ipv4_0000", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp4\", &net.UDPAddr{IP: net.IPv4(0, 0, 0, 0), Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp4_omitted_ip", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp4\", &net.UDPAddr{Port: 0}) }\n", "omitted IP (wildcard) forbidden"},
		{"udp4_parseip_zero", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp4\", &net.UDPAddr{IP: net.ParseIP(\"0.0.0.0\"), Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_nil_addr", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", nil) }\n", "must pass &net.UDPAddr"},
		{"udp6_unspecified", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.IPv6unspecified, Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_ipv6zero", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.IPv6zero, Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_omitted_ip", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{Port: 0}) }\n", "omitted IP (wildcard) forbidden"},
		{"udp6_parseip_colon", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.ParseIP(\"::\"), Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_parseip_colon0", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.ParseIP(\"::0\"), Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_parseip_spaces", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.ParseIP(\" 2606:4700::1 \"), Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_empty_ip_lit", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.IP{}, Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_ip_nil_conv", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.IP(nil), Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_ip_make_bytes", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: net.IP(make([]byte, 16)), Port: 0}) }\n", "wildcard or nil IP forbidden"},
		{"udp6_make_net_ip", "package p2p\nimport \"net\"\nfunc w() { _, _ = net.ListenUDP(\"udp6\", &net.UDPAddr{IP: make(net.IP, 16), Port: 0}) }\n", "wildcard or nil IP forbidden"},
	} {
		t.Run("isolated_"+tc.name, func(t *testing.T) {
			root := plantModule(t, map[string]string{"internal/p2p/wild.go": tc.src})
			bad := p2pHardeningViolations(t, root)
			joined := strings.Join(bad, "\n")
			if !strings.Contains(joined, tc.wantMsg) {
				t.Errorf("planted wildcard %s did not trigger %q; got:\n%s", tc.name, tc.wantMsg, joined)
			}
		})
	}

	// 5. TCP / HTTP / generic listeners in internal/p2p.
	rootTCP := plantModule(t, map[string]string{
		"internal/p2p/tcp1.go": "package p2p\nimport \"net\"\nfunc t1() { _, _ = net.Listen(\"tcp\", \"127.0.0.1:0\") }\n",
		"internal/p2p/tcp2.go": "package p2p\nimport \"net\"\nfunc t2() { _, _ = net.ListenTCP(\"tcp4\", nil) }\n",
		"internal/p2p/tcp3.go": "package p2p\nimport \"net/http\"\nfunc t3() { _ = http.ListenAndServe(\"127.0.0.1:0\", nil) }\n",
		"internal/p2p/tcp4.go": "package p2p\nimport \"net\"\nfunc t4() { _, _ = net.ListenPacket(\"udp4\", \"0.0.0.0:0\") }\n",
		"internal/p2p/tcp5.go": "package p2p\nimport (\n\t\"context\"\n\t\"net\"\n)\nfunc t5() { var lc net.ListenConfig; _, _ = lc.Listen(context.Background(), \"tcp\", \":0\") }\n",
	})
	badTCP := p2pHardeningViolations(t, rootTCP)
	for _, want := range []string{
		"internal/p2p/tcp1.go",
		"internal/p2p/tcp2.go",
		"internal/p2p/tcp3.go",
		"internal/p2p/tcp4.go",
		"internal/p2p/tcp5.go",
	} {
		if !containsFile(badTCP, want) {
			t.Errorf("planted TCP/HTTP listener in %s not caught; got:\n%s", want, strings.Join(badTCP, "\n"))
		}
	}
}
