package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppJSRemarks(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; remarks test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* 账号备注 start */');
const end = src.indexOf('/* 账号备注 end */');
if (start < 0 || end < 0 || end < start) throw new Error('remarks region not found');
const esc = s => String(s == null ? '' : s)
  .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
  .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
const store = new Map();
const localStorage = {
  getItem: k => store.has(k) ? store.get(k) : null,
  setItem: (k, v) => store.set(k, String(v)),
  removeItem: k => store.delete(k),
};
const ctx = { localStorage, esc, JSON, Object, String };
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '\nthis.api = { remarksAll, remarkOf, remarkName, setRemark };', ctx);
const a = ctx.api;
a.setRemark('aaaaaaaa-1111', '<主力>');
const first = {
  key: [...store.keys()][0],
  value: a.remarkOf('aaaaaaaa-2222'),
  html: a.remarkName('aaaaaaaa-2222', 'AAA'),
};
a.setRemark('aaaaaaaa-1111', '   ');
const cleared = a.remarkOf('aaaaaaaa-1111');
const clearKeys = Object.keys(JSON.parse(store.get('wb2api.remarks.v1'))).length;

const ctx2 = {
  localStorage: {
    getItem: () => { throw new Error('denied'); },
    setItem: () => { throw new Error('denied'); },
    removeItem: () => {},
  },
  esc, JSON, Object, String,
};
vm.createContext(ctx2);
vm.runInContext(src.slice(start, end) + '\nthis.api = { remarkOf, setRemark };', ctx2);
const fallback = ctx2.api.remarkOf('aaaaaaaa');

const ctx3 = {
  localStorage: {
    getItem: () => null,
    setItem: () => { throw new Error('quota'); },
    removeItem: () => {},
  },
  esc, JSON, Object, String,
};
vm.createContext(ctx3);
vm.runInContext(src.slice(start, end) + '\nthis.api = { remarkOf, setRemark };', ctx3);
let setThrow = '';
try { ctx3.api.setRemark('bbbbbbbb-3333', 'boom'); } catch (e) { setThrow = String(e && e.message || e); }
const inMem = ctx3.api.remarkOf('bbbbbbbb-3333');
process.stdout.write(JSON.stringify({ key: first.key, value: first.value, html: first.html, cleared, clearKeys, fallback, setThrow, inMem }));`
	f, err := os.CreateTemp(t.TempDir(), "remarks-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("remarks node test failed: %v\n%s", err, out)
	}
	const want = `{"key":"wb2api.remarks.v1","value":"<主力>","html":"&lt;主力&gt;<span class=\"rm-ghost\">AAA</span>","cleared":"","clearKeys":0,"fallback":"","setThrow":"","inMem":"boom"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("remarks=%s\nwant %s", strings.TrimSpace(string(out)), want)
	}
}

func TestPanelIndexRemarksWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="btnRemarks"`, `id="remVeil"`, `id="remList"`, `id="btnRemSave"`, `id="btnRemClose"`} {
		if !strings.Contains(string(html), want) {
			t.Fatalf("index.html missing %s", want)
		}
	}
	src, err := filepath.Abs("app.js")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"remarkName(s.uid", "remarkName(uid", "remarkName(x.key"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("app.js missing remark integration %q", want)
		}
	}
}
