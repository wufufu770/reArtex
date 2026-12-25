package db

import (
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// schema_ready_test.go 钉两条接线不变量（v0.9.16 事故面的机器防线）：
//
//  1. 每个懒执行 memo 变量（*Ready sync.Map）都要在 markRuntimeSchemasReady 里
//     登记（形态 name.Store(pool)）——漏登记 ⇒ 受限角色运行期懒执行 DDL 被
//     permission denied for schema public（42501）拒掉（表现=第一次访问那个功能
//     报权限错）；0.17.82 部署的 [rsi] / [nuclei] / [validation-queue] 三处循环
//     即此，同类漏登记共 46 个。
//  2. 每个 Ensure*Schema / Ensure*Table 都要在 db.Open 的启动接线段点名——漏接
//     线 ⇒ 标记在而表没建（42P01），启动期不暴露、首次访问才炸。
//
// 两条合起来才成立「标记就位 ⇒ DDL 已由启动期（迁移连接或 bootstrap）应用过」。
// 这两条是 markRuntimeSchemasReady 注释里「一一对应」规则的机器核对：改名单
// 不同步、新增层忘登记/忘接线，跑一次 go test ./db/ 就红。
//
// 断言作用域严格限定在对应**函数体内**（go/parser+ast 提取函数体，注释按词法
// 单元剥离）：注释里的同名文本、函数外的同名字串、其他文件的同名声明都不算接线。

// dbSource 读 db 包非测试源码（键=文件名）。测试自身路径由 runtime.Caller 定位，
// 不依赖 go test 的工作目录。
func dbSource(t *testing.T) map[string]string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("定位测试文件失败")
	}
	dir := filepath.Dir(self)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读 db 包目录: %v", err)
	}
	srcs := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("读 %s: %v", name, err)
		}
		srcs[name] = string(b)
	}
	// db 包是大包；数量骤降=读取面坏了，别静默放过。
	if len(srcs) < 50 {
		t.Fatalf("db 包源码读取异常（%d 个文件）", len(srcs))
	}
	return srcs
}

// stripLineComments 用 go/scanner 按词法单元把注释替换为等长空白（保留换行）。
// 断言面只认**代码**：把登记行注释掉就该红；字符串字面量里的 "//" 或 "/*"
// 不再被误当注释起点（旧版按行 strings.Index("//") 会被字符串字面量骗过）。
func stripLineComments(src string) string {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, []byte(src), func(token.Position, string) {}, scanner.ScanComments)
	b := []byte(src)
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.COMMENT {
			continue
		}
		start := file.Offset(pos)
		for i := 0; i < len(lit) && start+i < len(b); i++ {
			if b[start+i] != '\n' {
				b[start+i] = ' '
			}
		}
	}
	return string(b)
}

// funcBody 用 go/parser+ast 提取指定顶层函数的函数体（仅代码，已剥注释）。
// 这样登记/接线断言只在该函数体内生效，不会被函数外同名文本或注释绕过。
func funcBody(src, name string) (string, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "src.go", src, 0)
	if err != nil {
		return "", false
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != name || fn.Body == nil {
			continue
		}
		start := fset.Position(fn.Body.Lbrace).Offset
		end := fset.Position(fn.Body.Rbrace).Offset + 1
		return stripLineComments(src[start:end]), true
	}
	return "", false
}

// TestStripLineCommentsRespectsStringLiterals 钉住词法剥离：注释被清空，
// 字符串里的 "//" 后内容不被截断。
func TestStripLineCommentsRespectsStringLiterals(t *testing.T) {
	src := "const url = \"http://example.com\" // fooReady.Store(pool)\nfooReady.Store(pool)\n"
	got := stripLineComments(src)
	if !strings.Contains(got, `"http://example.com"`) {
		t.Fatalf("字符串字面量被误剥: %q", got)
	}
	if strings.Count(got, "fooReady.Store(pool)") != 1 {
		t.Fatalf("行注释未被剥离: %q", got)
	}
}

// TestSchemaReadyMemoRegistered 钉不变量 1：memo 变量与 markRuntimeSchemasReady
// 函数体内的名单一一对应。
func TestSchemaReadyMemoRegistered(t *testing.T) {
	srcs := dbSource(t)
	decl := regexp.MustCompile(`(\w+Ready)\s+sync\.Map`)
	role, ok := funcBody(srcs["role.go"], "markRuntimeSchemasReady")
	if !ok {
		t.Fatal("role.go 缺 markRuntimeSchemasReady 函数体")
	}
	seen := map[string]bool{}
	for name, src := range srcs {
		for _, m := range decl.FindAllStringSubmatch(stripLineComments(src), -1) {
			v := m[1]
			if seen[v] {
				continue
			}
			seen[v] = true
			if !strings.Contains(role, v+".Store(pool") {
				t.Errorf("memo 变量 %s（%s）未在 markRuntimeSchemasReady 登记——"+
					"受限角色运行期懒执行 DDL 会被 42501 拒（v0.9.16 事故面）", v, name)
			}
		}
	}
	// 全包 memo 规模下界：枚举面（正则/读文件）坏掉时别静默零断言通过。
	if len(seen) < 70 {
		t.Fatalf("memo 变量枚举异常（%d 个）", len(seen))
	}
}

// TestEnsureFunctionsStartupWired 钉不变量 2：每个 Ensure*Schema / Ensure*Table
// 都要在 db.Open 函数体内点名。
func TestEnsureFunctionsStartupWired(t *testing.T) {
	srcs := dbSource(t)
	// 接收者不限定 (d *DB)：任意接收者或无接收者的 Ensure* 定义都纳入枚举面。
	def := regexp.MustCompile(`func\s+(?:\([^)]*\)\s+)?(Ensure\w+(?:Schema|Table))\s*\(`)
	dbGo, ok := funcBody(srcs["db.go"], "Open")
	if !ok || dbGo == "" {
		t.Fatal("db.go 缺 Open 函数体")
	}
	seen := map[string]bool{}
	for name, src := range srcs {
		for _, m := range def.FindAllStringSubmatch(stripLineComments(src), -1) {
			fn := m[1]
			if seen[fn] {
				continue
			}
			seen[fn] = true
			if !strings.Contains(dbGo, fn+"(") {
				t.Errorf("Ensure 函数 %s（%s）未在 db.Open 启动接线——"+
					"受限角色下该层要么 42501 要么表缺失（42P01）", fn, name)
			}
		}
	}
	if len(seen) < 70 {
		t.Fatalf("Ensure 函数枚举异常（%d 个）", len(seen))
	}
}
