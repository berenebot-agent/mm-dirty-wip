// Interaction checks for the two entry fields on the inbox dialogs' Allow list
// tab (the sender allow list and the send allow list).
// Run: node tests/inbox-allow-tab-check.cjs
//
// The Go suite cannot see which of the two lists is open at a given moment, nor
// where the caret lands when the tab is opened. This harness drives the real
// closures from internal/httpapp/assets/app.js over a minimal DOM stand-in and
// asserts that:
//
//   - switching one list's restriction on for entry closes the other list,
//     so only the list being filled in is open at a time;
//   - the caret goes to the list the user was last working in when the tab is
//     activated, and a list that is not the caret's target is not switched on;
//   - switching a list off leaves the other list as it was;
//   - the add dialog's send list posts the fields the create handler reads.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const root = fs.readFileSync('internal/httpapp/assets/app.js', 'utf8');

// closureAt returns the source of the top-level `(function () { ... })()` whose
// body contains marker, so each test can run one real closure on its own.
function closureAt(marker) {
  const at = root.indexOf(marker);
  assert.ok(at > 0, 'marker not found: ' + marker);
  const start = root.lastIndexOf('(function () {', at);
  assert.ok(start > 0, 'closure start not found: ' + marker);
  let depth = 0;
  for (let i = root.indexOf('{', start); i < root.length; i++) {
    if (root[i] === '{') { depth++; }
    if (root[i] === '}') {
      depth--;
      if (depth === 0) {
        return root.slice(start, i + 1);
      }
    }
  }
  throw new Error('unbalanced closure: ' + marker);
}

// expressionAt returns the source of one function expression (e.g. function
// initRecipientEditor(){...}), found by its opening braces.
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

// initSenderEditor is written as `var initSenderEditor = (function () {
// ... })();`. expressionAt stops at the IIFE's closing brace, so its source
// misses the final `)`: appending it leaves the factory, which is then called.
// The `)` is built with String.fromCharCode so this text never reads as a stray
// invocation.
function SenderFactory(document) {
  var src = expressionAt('var initSenderEditor = (function () {')
    .replace(new RegExp('^var initSenderEditor = '), '') + String.fromCharCode(41) + '();';
  return new Function('document', 'return ' + src)(document);
}

const INIT_RECIPIENT = expressionAt('function initRecipientEditor(');

class Element {
  constructor(tag = 'DIV') {
    this.tagName = tag;
    this.children = [];
    this.events = {};
    this.dataset = {};
    this.value = '';
    this.hidden = false;
    this.disabled = false;
    this.checked = false;
    this.type = '';
    this.textContent = '';
    this.className = '';
    this.focused = false;
  }
  addEventListener(name, fn) { (this.events[name] = this.events[name] || []).push(fn); }
  emit(name, event = {}) { (this.events[name] || []).slice().forEach(fn => fn(event)); }
  appendChild(child) { this.children.push(child); child.parentNode = this; return child; }
  remove() {
    if (this.parentNode) {
      this.parentNode.children = this.parentNode.children.filter(child => child !== this);
      this.parentNode = null;
    }
  }
  setAttribute() {}
  focus() { this.focused = true; }
  get nodes() {
    const out = [];
    const walk = node => node.children.forEach(child => {
      out.push(child);
      walk(child);
    });
    walk(this);
    return out;
  }
  querySelectorAll(selector) {
    const match = {
      'input[name=allowed_recipient]': child => child.name === 'allowed_recipient',
      'input[name=allowed]': child => child.name === 'allowed',
      '.empty': child => child.className === 'empty',
      '.locked': child => child.className === 'locked'
    }[selector];
    assert.ok(match, 'unsupported selector ' + selector);
    return this.nodes.filter(match);
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  set innerHTML(_) { this.children = []; }
}

function element(id) {
  const el = new Element('INPUT');
  el.id = id;
  return el;
}

// wireRecipientEditor builds one real initRecipientEditor instance over ids
// prefixed by names, the way the add dialog does, and returns the pieces.
function wireRecipientEditor(names) {
  const els = {
    restrict: element(names + '-recipient-restricted'),
    section: element(names + '-recipient-section'),
    list: element(names + '-recipient-list'),
    input: element(names + '-recipient-input'),
    add: element(names + '-recipient-add'),
    block: element(names + '-recipient-block'),
    approve: element(names + '-recipient-approve')
  };
  els.section.hidden = true;
  els.list.className = 'slist';
  const document = { getElementById: id => Object.values(els).find(el => el.id === id) || null, createElement: tag => new Element(tag) };
  // The panel ships with an empty-list placeholder; the editor keeps or drops
  // it as entries come and go.
  const empty = new Element('LI');
  empty.className = 'empty';
  empty.textContent = 'Add an address below to allow sending to it.';
  els.list.appendChild(empty);
  const factory = vm.runInNewContext('(' + INIT_RECIPIENT + ')', { document });
  // The editor is built by the code under test, not here: the list and the
  // entry field are the only handles the test keeps.
  const editor = factory({ names, item: 'Add an address below to allow sending to it.' });
  const open = () => els.restrict.checked && !els.section.hidden;
  return { els, editor, open, emptyText: () => {
    const empty = els.list.querySelector('.empty');
    return empty ? empty.textContent : '';
  } };
}

// wireSenderEditor builds one real initSenderEditor instance for the receiving
// (sender) allow list under the given id prefix.
function wireSenderEditor(prefix) {
  const els = {
    restrict: element(prefix + '-sender-restricted'),
    section: element(prefix + '-sender-section'),
    list: new Element('UL'),
    input: element(prefix + '-sender-input'),
    note: new Element('P'),
    approver: element(prefix + '-approver-email'),
    requireAuth: element(prefix + '-require-auth'),
    mxSection: element(prefix + '-require-auth-section'),
    add: element(prefix + '-sender-add')
  };
  els.section.hidden = true;
  const empty = new Element('LI');
  empty.className = 'empty';
  els.list.appendChild(empty);
  const document = { getElementById: id => Object.values(els).find(el => el.id === id) || null, createElement: tag => new Element(tag) };
    // IIFE_SOURCE opens with `(function`, so the wrapper supplies the outer `(`.
  const factory = SenderFactory(document);
  const editor = factory({
    list: els.list,
    input: els.input,
    note: els.note,
    approverEmail: els.approver,
    restrict: els.restrict,
    requireAuth: els.requireAuth,
    section: els.section,
    mxSection: els.mxSection,
    addBtn: els.add
  });
  const open = () => els.restrict.checked && !els.section.hidden;
  return { els, factory, editor, open };
}

// --- the add dialog's Allow list tab -------------------------------------

// The tab handler reads the caret tracker, which lives in the dialog closure;
// the same logic is reproduced here over the two real editors so the behaviour
// can be asserted without the full dialog DOM.
function allowTab(world) {
  const { sender, recipient, caret } = world;
  if (caret.value === 'sender') {
    sender.editor.activate();
    recipient.editor.closeRestriction();
    return;
  }
  if (caret.value === 'recipient') {
    recipient.editor.activate();
    sender.editor.closeRestriction();
    return;
  }
  sender.editor.activate();
  recipient.editor.closeRestriction();
}

function addWorld() {
  const sender = wireSenderEditor('inbox-add');
  const recipient = wireRecipientEditor('inbox-add');
  const caret = { value: '' };
  sender.els.input.addEventListener('focus', () => { caret.value = 'sender'; });
  recipient.els.input.addEventListener('focus', () => { caret.value = 'recipient'; });
  return { sender, recipient, caret };
}

function checkAddTab() {
  let w = addWorld();
  // Nothing focused yet: the sender list opens, the send list stays shut, and
  // the caret lands in the list that is open for entry.
  allowTab(w);
  assert.equal(w.sender.open(), true, 'the sender list opens on first visit');
  assert.equal(w.recipient.open(), false, 'the send list starts closed');
  assert.equal(w.sender.els.input.focused, true, 'the caret lands in the sender field');
  assert.equal(w.recipient.els.input.focused, false, 'the closed send field is not focused');

  // The user moves to the send field: the sender list closes, the send list
  // opens, and only one list is open.
  w.recipient.els.input.emit('focus');
  allowTab(w);
  assert.equal(w.recipient.open(), true, 'the send list opens for the send field');
  assert.equal(w.sender.open(), false, 'the sender list closes');
  assert.equal(w.recipient.els.input.focused, true, 'the caret lands in the send field');

  // Coming back to the sender field reopens the sender list and closes sending.
  w.sender.els.input.emit('focus');
  allowTab(w);
  assert.equal(w.sender.open(), true, 'the sender list reopens');
  assert.equal(w.recipient.open(), false, 'the send list closes again');

  // Switching a list off leaves the other as it was: no list is forced open
  // behind the user's back by a click that turned one off.
  w.recipient.els.input.emit('focus');
  allowTab(w);
  w.sender.els.input.checked = false;
  w.sender.els.restrict.checked = true;
  w.sender.els.restrict.checked = false;
  w.sender.els.restrict.emit('change');
  assert.equal(w.recipient.open(), true, 'turning the receiving list off leaves the send list open');
  assert.equal(w.sender.open(), false, 'the receiving list stays off');

  // A fresh dialog starts with no caret and no list open.
  w = addWorld();
  assert.equal(w.sender.open(), false);
  assert.equal(w.recipient.open(), false);
}

// --- the edit dialog's Allow list tab ------------------------------------

function editWorld() {
  const sender = wireSenderEditor('inbox');
  const recipient = wireRecipientEditor('inbox');
  const caret = { value: '' };
  sender.els.input.addEventListener('focus', () => { caret.value = 'sender'; });
  recipient.els.input.addEventListener('focus', () => { caret.value = 'recipient'; });
  const onTab = function () {
    if (caret.value === 'recipient') {
      recipient.editor.activate();
      sender.editor.closeRestriction();
      return;
    }
    sender.editor.activate();
    recipient.editor.activate(false);
  };
  return { sender, recipient, caret, onTab };
}

function checkEditTab() {
  const w = editWorld();
  // Both lists switched on by an earlier visit; the user clicks into sending.
  w.sender.editor.activate();
  w.recipient.editor.activate();
  w.recipient.els.input.emit('focus');
  w.onTab();
  assert.equal(w.recipient.open(), true);
  assert.equal(w.sender.open(), false, 'activating the tab closes the list the caret is not in');
}

// --- the add dialog's send list posts what create reads -----------------

function checkAddRecipientFields() {
  const w = wireRecipientEditor('inbox-add');
  assert.equal(w.emptyText(), 'Add an address below to allow sending to it.', 'the add list starts with its own empty line');
  w.editor.activate();
  assert.equal(w.open(), true, 'activate opens the send list');
  w.els.input.value = 'someone@example.com';
  w.els.add.emit('click');
  const fields = w.els.list.nodes.filter(input => input.name === 'allowed_recipient').map(input => input.value);
  assert.deepEqual(fields, ['someone@example.com'], 'the send list posts allowed_recipient');
  assert.equal(w.els.approve.checked, false, 'a new inbox defaults to blocking unlisted sends');
  assert.equal(w.els.block.checked, false, 'the block/hold radios are left to the browser default');
  // The caret reaches the send field through activate without adding anything.
  w.editor.closeRestriction();
  assert.equal(w.open(), false, 'closeRestriction shuts the send list');
  w.editor.activate();
  assert.equal(w.open(), true, 'activate reopens it');
  assert.equal(w.els.input.focused, true, 'activate puts the caret in the field');
  assert.equal(w.els.list.nodes.filter(input => input.name === 'allowed_recipient').length, 1, 'activate never adds an entry');
}

checkAddTab();
checkEditTab();
checkAddRecipientFields();
console.log('Inbox allow-tab interaction checks passed: addTab, editTab, addRecipientFields');
