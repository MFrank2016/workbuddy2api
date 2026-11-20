package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAppJSExpiryFold(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry fold test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* 到期折叠 start */');
const end = src.indexOf('/* 到期折叠 end */');
if (start < 0 || end < 0 || end < start) throw new Error('expiry fold region not found');
const store = new Map();
const localStorage = {
  getItem: k => store.has(k) ? store.get(k) : null,
  setItem: (k, v) => store.set(k, String(v)),
};
const sinks = {};
const mk = id => (sinks[id] = sinks[id] || { hidden: false, textContent: '' });
const ctx = { localStorage, $: id => mk(id) };
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '\nthis.api = { expFoldApply, expFoldToggle };', ctx);
ctx.api.expFoldApply();
const initial = { hidden: mk('expPad').hidden, label: mk('btnExpFold').textContent };
ctx.api.expFoldToggle();
const folded = { hidden: mk('expPad').hidden, stored: store.get('wb2api.expfold.v1'), label: mk('btnExpFold').textContent };
ctx.api.expFoldToggle();
const unfolded = { hidden: mk('expPad').hidden, stored: store.get('wb2api.expfold.v1'), label: mk('btnExpFold').textContent };
process.stdout.write(JSON.stringify({ initial, folded, unfolded }));`
	f, err := os.CreateTemp(t.TempDir(), "expfold-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry fold node test failed: %v\n%s", err, out)
	}
	const want = `{"initial":{"hidden":false,"label":"收起"},"folded":{"hidden":true,"stored":"1","label":"展开"},"unfolded":{"hidden":false,"stored":"0","label":"收起"}}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("expiry fold=%s\nwant %s", strings.TrimSpace(string(out)), want)
	}
}

func TestAppJSExpiryFoldTogglesWhenStorageThrows(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry fold test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* 到期折叠 start */');
const end = src.indexOf('/* 到期折叠 end */');
if (start < 0 || end < 0 || end < start) throw new Error('expiry fold region not found');
const localStorage = {
  getItem: () => { throw new Error('denied'); },
  setItem: () => { throw new Error('denied'); },
};
const sinks = {};
const mk = id => (sinks[id] = sinks[id] || { hidden: false, textContent: '' });
const ctx = { localStorage, $: id => mk(id) };
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '\nthis.api = { expFoldToggle };', ctx);
let threw = '';
try { ctx.api.expFoldToggle(); } catch (e) { threw = String(e && e.message || e); }
process.stdout.write(JSON.stringify({ hidden: mk('expPad').hidden, label: mk('btnExpFold').textContent, threw }));`
	f, err := os.CreateTemp(t.TempDir(), "expfold-throw-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry fold storage-throw node test failed: %v\n%s", err, out)
	}
	const want = `{"hidden":true,"label":"展开","threw":""}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("expiry fold with throwing storage=%s\nwant %s", strings.TrimSpace(string(out)), want)
	}
}

func TestPanelIndexExpiryPadNotHidden(t *testing.T) {
	b, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(string(b), `id="expPad"`)
	if idx < 0 {
		t.Fatal(`index.html missing id="expPad"`)
	}
	lineStart := strings.LastIndex(string(b[:idx]), "\n") + 1
	lineEnd := strings.Index(string(b[idx:]), "\n")
	if lineEnd < 0 {
		lineEnd = len(b) - idx
	}
	line := string(b[lineStart : idx+lineEnd])
	if strings.Contains(line, "hidden") {
		t.Fatalf("expPad 元素不得带 hidden（默认展开），实际行：%s", strings.TrimSpace(line))
	}
	if !strings.Contains(string(b), `id="btnExpFold"`) {
		t.Fatal(`index.html missing id="btnExpFold"`)
	}
}
