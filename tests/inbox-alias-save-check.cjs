const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync('internal/httpapp/assets/app.js', 'utf8');
function section(start, end, from = 0) {
  const first = source.indexOf(start, from);
  const last = source.indexOf(end, first);
  assert.ok(first >= 0 && last > first, start);
  return source.slice(first, last);
}

class Element {
  children = [];
  dataset = {};
  handlers = {};
  value = '';
  classList = { add() {}, remove() {} };
  appendChild(child) {
    child.parent = this;
    this.children.push(child);
  }
  remove() { this.parent.children = this.parent.children.filter(child => child !== this); }
  setAttribute() {}
  addEventListener(event, handler) { this.handlers[event] = handler; }
  click() { this.handlers.click(); }
  focus() { this.focused = true; }
  set innerHTML(_) { this.children = []; }
  querySelectorAll(selector) {
    return this.children.flatMap(child => ({
      '.empty': child.className === 'empty',
      'li.alias-row': child.className === 'alias-row',
      '.alias-row-name': child.className === 'alias-row-name',
      '.alias-row-addr': child.className === 'alias-row-addr',
      'input[name=alias]': child.name === 'alias',
      'input[name=alias_name]': child.name === 'alias_name'
    })[selector] ? [child] : child.querySelectorAll(selector));
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0]; }
}

const form = new Element();
const list = new Element();
const ids = ['add', 'editor', 'editor-name', 'editor-local', 'editor-domain', 'editor-error', 'editor-save', 'editor-cancel'];
const fields = Object.fromEntries(ids.map(id => [`inbox-alias-${id}`, new Element()]));
const field = id => fields[`inbox-alias-editor-${id}`];
field('domain').options = [{ value: 'example.com' }];
let activeTab = 'identity';
let syncCalls = 0;
const context = vm.createContext({
  form,
  editAliasList: list,
  document: { getElementById: id => fields[id], createElement: () => new Element() },
  dlg: { querySelector(selector) {
    assert.equal(selector, '[data-inbox-tab=aliases]');
    return { click() { activeTab = 'aliases'; } };
  } },
  refreshEditSender() {},
  syncAutoActionsToMainForm() { syncCalls++; },
  syncStagedKeyRoles() { syncCalls++; },
  inboxSubmitting: false
});
vm.runInContext(section('var initAliasEditor =', '\n// externalAliasBase'), context);
vm.runInContext(section('  var aliasEditor =', '\n  function escapeConnector', source.indexOf('function refreshEditSender')), context);
vm.runInContext(section("  form.addEventListener('submit', function (event)", '\n  if (connectorsForm)', source.indexOf('var inboxSubmitting = false')), context);

function save() {
  let prevented = false;
  context.inboxSubmitting = false;
  syncCalls = 0;
  form.handlers.submit({ preventDefault() { prevented = true; } });
  assert.equal(context.inboxSubmitting, !prevented);
  assert.equal(syncCalls, prevented ? 0 : 2);
  return !prevented;
}

const add = fields['inbox-alias-add'];
const rows = () => list.querySelectorAll('li.alias-row');
context.aliasEditor.setAliases('', '');
add.click();
assert.equal(save(), true, 'blank alias does not block inbox save');
assert.equal(rows().length, 0);

field('name').value = 'Sales';
assert.equal(save(), false, 'partial alias blocks inbox save');
assert.equal(activeTab, 'aliases');
assert.equal(field('local').focused, true);
assert.match(field('error').textContent, /valid email local part/);
assert.equal(field('name').value, 'Sales');

activeTab = 'quota';
field('local').value = ' Sales ';
assert.equal(save(), true, 'valid alias saves from a different tab');
assert.equal(activeTab, 'quota');
assert.equal(rows()[0].querySelector('input[name=alias]').value, 'sales@example.com');
assert.equal(rows()[0].querySelector('input[name=alias_name]').value, 'Sales');
assert.equal(save(), true, 'submitting again does not stage the alias twice');
assert.equal(rows().length, 1);

add.click();
field('name').value = 'Duplicate';
field('local').value = 'Sales';
assert.equal(save(), false);
assert.match(field('error').textContent, /already exists/);
field('cancel').click();
assert.equal(save(), true, 'cancel discards the pending alias');

const row = rows()[0];
const edit = row.children.find(child => child.title === 'Edit');
edit.click();
field('name').value = 'Billing';
field('local').value = 'billing';
field('save').click();
edit.click();
assert.equal(field('local').value, 'billing', 'reopening shows the staged edit');
field('name').value = 'Accounts';
assert.equal(save(), true, 'footer saves a pending edit to an existing alias');
assert.equal(rows().length, 1);
assert.equal(row.querySelector('input[name=alias_name]').value, 'Accounts');

add.click();
field('name').value = 'Discard';
context.aliasEditor.setAliases('legacy@example.com', '');
assert.equal(save(), true, 'opening another inbox discards the old draft');
const legacyEdit = rows()[0].children.find(child => child.title === 'Edit');
legacyEdit.click();
assert.equal(save(), true, 'opening a legacy alias without making changes does not require a name');
console.log('inbox alias save checks passed');
