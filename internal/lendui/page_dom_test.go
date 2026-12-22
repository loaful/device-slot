package lendui_test

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
)

// fakePageJS is the preamble of every Node test that runs assets/app.js: a
// minimal DOM holding exactly the ids of assets/index.html, so a test cannot
// keep passing against an element the page no longer has.
func fakePageJS(t *testing.T) string {
	t.Helper()
	html, err := os.ReadFile("assets/index.html")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range regexp.MustCompile(`\bid="([^"]+)"`).FindAllSubmatch(html, -1) {
		ids = append(ids, string(m[1]))
	}
	if len(ids) == 0 {
		t.Fatal("assets/index.html declares no ids")
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		t.Fatal(err)
	}
	return "const PAGE_IDS = " + string(raw) + ";\n" + fakeElementJS
}

const fakeElementJS = `
const ZH_NAVIGATOR = { languages: ["zh-CN"] };
function makeElement(id, doc) {
  let disabled = false;
  let text = "";
  const el = {
    id, hidden: false, checked: false, open: false,
    className: "", type: "", name: "", value: "",
    style: {}, attrs: {}, children: [], listeners: {}, parentNode: null,
    get disabled() { return disabled; },
    set disabled(v) {
      disabled = Boolean(v);
      if (disabled && doc && doc.activeElement === el) doc.activeElement = doc.body;
    },
    get textContent() { return el.children.length ? el.children.map((c) => c.textContent).join("") : text; },
    set textContent(v) { el.children.length = 0; text = String(v); },
    get firstChild() { return el.children[0] || null; },
    setAttribute(k, v) { el.attrs[k] = String(v); },
    getAttribute(k) { return Object.hasOwn(el.attrs, k) ? el.attrs[k] : null; },
    appendChild(child) { child.parentNode = el; el.children.push(child); return child; },
    removeChild(child) {
      const at = el.children.indexOf(child);
      if (at >= 0) el.children.splice(at, 1);
      child.parentNode = null;
      if (doc && (doc.activeElement === child || child.children.includes(doc.activeElement))) doc.activeElement = doc.body;
      return child;
    },
    addEventListener(ev, fn) { (el.listeners[ev] ||= []).push(fn); },
    click() { for (const fn of el.listeners.click || []) fn(); },
    dispatch(ev) { for (const fn of el.listeners[ev] || []) fn(); },
    focus() { if (!disabled && doc) doc.activeElement = el; }
  };
  return el;
}
`
