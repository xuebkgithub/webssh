package tunnel

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// internal/ 里发 HTTP 请求和拨 WebSocket 的地方都要显式给出客户端：连 Relay 的要用
// RelayConfig.HTTPClient()（或 vault 里带指纹的传输），这样固定的证书指纹才会生效。
// 用了 http.DefaultClient、http.Get 这类隐含默认客户端的写法，或者 websocket.Dial 没有传
// HTTPClient，就会在固定了指纹时按系统 CA 去校验自签证书（连不上），或者在别处被照抄。
func TestNoDefaultHTTPClient(t *testing.T) {
	implicit := map[string]bool{"DefaultClient": true, "Get": true, "Head": true, "Post": true, "PostForm": true}
	fset := token.NewFileSet()
	checked := 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// vaulttest、sshtest 这类只给测试用的辅助包不算：它们不连 Relay，也不进程序。
		if d.IsDir() && path != ".." && strings.HasSuffix(d.Name(), "test") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		checked++
		httpName, wsName := importName(f, "net/http", "http"), importName(f, "github.com/coder/websocket", "websocket")
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && httpName != "" && id.Name == httpName && implicit[x.Sel.Name] {
					t.Errorf("%s: 用了 http.%s，应显式给出客户端（连 Relay 的用 RelayConfig.HTTPClient()）", fset.Position(x.Pos()), x.Sel.Name)
				}
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok || wsName == "" || sel.Sel.Name != "Dial" {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); !ok || id.Name != wsName {
					return true
				}
				if len(x.Args) < 3 || !hasHTTPClient(x.Args[2]) {
					t.Errorf("%s: websocket.Dial 没有在 DialOptions 里给出 HTTPClient", fset.Position(x.Pos()))
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 50 {
		t.Fatalf("只检查了 %d 个文件，目录可能不对", checked)
	}
}

// importName 返回文件里导入 path 用的名字，没有导入时为空串。
func importName(f *ast.File, path, def string) string {
	for _, imp := range f.Imports {
		if strings.Trim(imp.Path.Value, `"`) != path {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return def
	}
	return ""
}

// hasHTTPClient 报告实参是不是 &websocket.DialOptions{..., HTTPClient: ..., ...}。
func hasHTTPClient(arg ast.Expr) bool {
	u, ok := arg.(*ast.UnaryExpr)
	if !ok || u.Op != token.AND {
		return false
	}
	lit, ok := u.X.(*ast.CompositeLit)
	if !ok {
		return false
	}
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "HTTPClient" {
				return true
			}
		}
	}
	return false
}
