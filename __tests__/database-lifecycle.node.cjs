'use strict';
// Run with: node --test __tests__/database-lifecycle.node.cjs
// The real manager module is evaluated with native dependencies mocked; no Android build is needed.
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function deferred() {
  let resolve, reject;
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
}

function harness() {
  const state = { opened: 0, closed: 0, active: null, events: [], calls: [], gate: null, operationGate: null, transactionGate: null, failNextCreate: false };
  const missing = 'Database library.db is not open. There is no connection to the database.';
  const makeConnection = () => {
    if (state.active) throw new Error('already open');
    const id = ++state.opened;
    const connection = {
      async executeAsync(sql) {
        if (state.active !== connection) throw new Error(missing);
        state.calls.push({ id, sql });
        if (sql.startsWith('CREATE') && state.gate) {
          const gate = state.gate;
          state.gate = null;
          await gate.promise;
        }
        if (sql === 'UPDATE slow' && state.operationGate) {
          await state.operationGate.promise;
        }
        if (sql.startsWith('CREATE') && state.failNextCreate) {
          state.failNextCreate = false;
          throw new Error('initialization failed');
        }
        if (sql === 'SELECT unrelated_error') throw new Error('different failure');
        if (sql.startsWith('SELECT COUNT')) return { results: [{ count: 1 }] };
        if (sql === 'PRAGMA user_version;') return { results: [{ user_version: 6 }] };
        return { results: [{ connection: id }], rowsAffected: 1 };
      },
      async executeBatchAsync() {
        if (state.active !== connection) throw new Error(missing);
        return { rowsAffected: 1 };
      },
      async transaction(fn) {
        if (state.active !== connection) throw new Error(missing);
        if (state.transactionGate) await state.transactionGate.promise;
        await fn({ execute() {} });
      },
      close() {
        if (state.active !== connection) throw new Error(missing);
        state.active = null;
        state.closed++;
      },
    };
    state.active = connection;
    return connection;
  };
  let source = fs.readFileSync(path.join(__dirname, '../main/storage/DatabaseManager.js'), 'utf8');
  source = source.replace(/import[\s\S]*?from\s+['"][^'"]+['"];\s*/g, '');
  source = source.replace(/export \{ NitroSQLiteError \};/g, '');
  source = source.replace(/export (async function|const) /g, '$1 ');
  source += '\nglobalThis.testDatabase = database;';
  const scope = {
    open: makeConnection,
    NitroSQLiteError: Error,
    RNFS: { DocumentDirectoryPath: '/files', LibraryDirectoryPath: '/library', exists: async () => true },
    Platform: { OS: 'android', select: choices => choices.android },
    diagEvent: (name, fields) => state.events.push({ name, fields }),
    console: { log() {}, warn() {}, error() {} },
    from1to2: async () => {}, from2to3: async () => {}, from3to4: async () => {},
    from4to5: async () => {}, from5to6: async () => {},
  };
  vm.runInNewContext(source, scope, { filename: 'DatabaseManager.js' });
  return { db: scope.testDatabase, state, missing, lose: () => { state.active = null; } };
}

test('concurrent open waits for schema and opens only once', async () => {
  const { db, state } = harness();
  const gate = deferred(); state.gate = gate;
  let secondResolved = false;
  const first = db.open();
  await new Promise(setImmediate);
  const second = db.open().then(value => { secondResolved = true; return value; });
  await new Promise(setImmediate);
  assert.equal(state.opened, 1);
  assert.equal(secondResolved, false);
  gate.resolve();
  assert.equal(await first, await second);
  assert.equal(db.db, await first);
});

test('concurrent lost-connection reads reopen once and use the new connection', async () => {
  const { db, state, lose } = harness();
  const facade = await db.open();
  lose();
  const [a, b] = await Promise.all([facade.executeSql('SELECT work'), facade.executeSql('SELECT progress')]);
  assert.equal(state.opened, 2);
  assert.equal(a[0].rows.item(0).connection, 2);
  assert.equal(b[0].rows.item(0).connection, 2);
  assert.equal(db.db, facade);
  assert.ok(state.events.some(event => event.name === 'db_connection_lost'));
});

test('failed schema initialization closes candidate and next open can succeed', async () => {
  const { db, state } = harness(); state.failNextCreate = true;
  await assert.rejects(db.open(), /initialization failed/);
  assert.equal(db.db, null);
  assert.equal(state.active, null);
  assert.equal(state.closed, 1);
  await db.open();
  assert.equal(state.opened, 2);
});

test('writes, batches, and transactions fail once then a later operation reopens', async () => {
  for (const operation of [
    facade => facade.executeSql('INSERT INTO x VALUES (1)'),
    facade => facade.executeBatch([['UPDATE x SET y = 1']]),
    facade => facade.transaction(async () => {}),
  ]) {
    const { db, state, lose } = harness();
    const facade = await db.open(); lose();
    await assert.rejects(operation(facade), /is not open/);
    assert.equal(state.opened, 1, 'failed operation was not replayed');
    await operation(facade);
    assert.equal(state.opened, 2, 'later operation reopened');
  }
});

test('unrelated query errors are propagated without reopening', async () => {
  const { db, state } = harness();
  const facade = await db.open();
  await assert.rejects(facade.executeSql('SELECT unrelated_error'), /different failure/);
  assert.equal(state.opened, 1);
});

test('an existing DAO facade uses a reopened connection after explicit close', async () => {
  const { db, state } = harness();
  const facade = await db.open();
  await db.close();
  const [result] = await facade.executeSql('SELECT work');
  assert.equal(result.rows.item(0).connection, 2);
  assert.equal(state.closed, 1);
  assert.equal(db.db, facade);
});

test('close waits for ongoing initialization before closing', async () => {
  const { db, state } = harness();
  const gate = deferred(); state.gate = gate;
  const opening = db.open();
  await new Promise(setImmediate);
  const closing = db.close();
  gate.resolve();
  await opening;
  await closing;
  assert.equal(state.closed, 1);
  assert.equal(state.active, null);
  assert.equal(db.db, null);
});

test('close waits for an in-flight write and prevents new operations from using it', async () => {
  const { db, state } = harness();
  const facade = await db.open();
  const gate = deferred(); state.operationGate = gate;
  const write = facade.executeSql('UPDATE slow');
  await new Promise(setImmediate);
  const closing = db.close();
  const next = facade.executeSql('SELECT work');
  await new Promise(setImmediate);
  assert.equal(state.closed, 0);
  assert.equal(state.opened, 1);
  gate.resolve();
  await write;
  await closing;
  const [result] = await next;
  assert.equal(state.closed, 1);
  assert.equal(state.opened, 2);
  assert.equal(result.rows.item(0).connection, 2);
});

test('close waits for an in-flight transaction', async () => {
  const { db, state } = harness();
  const facade = await db.open();
  const gate = deferred(); state.transactionGate = gate;
  const transaction = facade.transaction(async () => {});
  await new Promise(setImmediate);
  const closing = db.close();
  await new Promise(setImmediate);
  assert.equal(state.closed, 0);
  gate.resolve();
  await transaction;
  await closing;
  assert.equal(state.closed, 1);
});
