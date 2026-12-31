// Interaction check for the Add inbox dialog's Primary / Default Address
// select: its primary option must be labelled with the real address being
// created (local@domain name), not the domain's internal ID. The add form's
// domain <select> posts the domain ID as its value and shows the domain name
// as its option text.
// Run: node tests/inbox-add-default-sender-check.cjs
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const root = fs.readFileSync('internal/httpapp/assets/app.js', 'utf8');

function expressionAt(marker) {
  const at = root.indexOf(marker);
  assert.ok(at >= 0, 'marker not found: ' + marker);
  const open = root.indexOf('{', at);
  let depth = 0;
  for (let i = open; i < root.length; i++) {
    if (root[i] === '{') { depth++; }
    if (root[i] === '}') {
      depth--;
      if (depth === 0) {
        return root.slice(at, i + 1);
      }
    }
  }
  throw new Error('unbalanced function: ' + marker);
}

const helpers = [
  expressionAt('function senderLabel('),
  expressionAt('function buildDefaultSenderSelect('),
  expressionAt('function currentAliasValues('),
  expressionAt('function aliasNameByAddress(')
].join('\n');

class El {
  constructor(tag = 'DIV') {
    this.tagName = tag;
    this.children = [];
    this.events = {};
    this.dataset = {};
    this.value = '';
    this.textContent = '';
    this.hidden = false;
  }
  reset() {}
  showModal() {}
  close() {}
  addEventListener(name, fn) { (this.events[name] = this.events[name] || []).push(fn); }
  emit(name) { (this.events[name] || []).slice().forEach(fn => fn({})); }
  appendChild(child) { this.children.push(child); return child; }
  set innerHTML(_) { this.children = []; }
  get options() { return this.children; }
  querySelectorAll() { return []; }
}

const byId = {};
const ids = ['inbox-dialog', 'inbox-add-form', 'inbox-add-default-sender', 'inbox-add-alias-list'];
ids.forEach(id => { byId[id] = new El(); });

const localEl = new El('INPUT');
const domainEl = new El('SELECT');
domainEl.value = 'dom_06g81r4sznjwz404aavdg9rtzr';
domainEl.children = [
  { value: 'dom_06g81r4sznjwz404aavdg9rtzr', textContent: 'mammoth.example', getAttribute() { return null; } }
];
Object.defineProperty(domainEl, 'selectedIndex', {
  get() { return domainEl.children.findIndex(o => o.value === domainEl.value); }
});
const displayEl = new El('INPUT');
const addBtn = new El('BUTTON');
byId['add-inbox'] = addBtn;

const document = {
  getElementById: id => byId[id] || null,
  createElement: tag => new El(tag),
  querySelector: sel => {
    if (sel === '#inbox-dialog [name=local]') { return localEl; }
    if (sel === '#inbox-dialog [name=domain]') { return domainEl; }
    if (sel === '#inbox-dialog [name=display]') { return displayEl; }
    return null;
  }
};

// Run the helper functions, then the add-dialog closure with every other
// document hook it reaches stubbed out as null.
const context = vm.createContext({
  document,
  dlg: byId['inbox-dialog'],
  form: byId['inbox-add-form'],
  initSenderEditor: () => ({ reset() {}, setMX() {}, focusInput() { return false; } }),
  initRecipientEditor: () => ({ set() {}, focusInput() { return false; } }),
  initAliasEditor: () => ({ reset() {}, setAliases() {} }),
  bindInboxSettingsShell() {}
});
vm.runInContext(helpers, context);

const marker = "(function () {\n  var dlg = document.getElementById('inbox-dialog');";
const start = root.indexOf(marker);
assert.ok(start >= 0, 'add inbox dialog closure not found');
let depth = 0;
let end = -1;
for (let i = root.indexOf('{', start); i < root.length; i++) {
  if (root[i] === '{') { depth++; }
  if (root[i] === '}') {
    depth--;
    if (depth === 0) { end = i + 1; break; }
  }
}
assert.ok(end > start, 'add dialog closure not found');
// end sits on the closing `}` of the function expression; the `()` invocation follows it.
const src = root.slice(start, end + 3);
vm.runInContext(src, context);

localEl.value = 'olympus';
displayEl.value = 'Olympus';
addBtn.emit('click');

const opts = byId['inbox-add-default-sender'].children;
assert.equal(opts.length, 1, 'no aliases yet: only the primary option');
assert.equal(opts[0].textContent, 'Olympus (olympus@mammoth.example)',
  'the primary option labels the real inbox address, not the domain id');
assert.ok(!opts[0].textContent.includes('dom_'), 'no internal domain id in the label');

// The local part alone must be enough to show the address.
localEl.value = 'sales';
localEl.emit('input');
assert.equal(byId['inbox-add-default-sender'].children[0].textContent, 'Olympus (sales@mammoth.example)');
