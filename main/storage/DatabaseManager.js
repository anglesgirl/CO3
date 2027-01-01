import { open, NitroSQLiteError } from 'react-native-nitro-sqlite';
import RNFS from 'react-native-fs';
import { Platform } from 'react-native';
import { diagEvent } from '../utils/diag';
import {
  from1to2,
  from2to3,
  from3to4,
  from4to5,
  from5to6,
} from './dbMigration';

const TARGET_VERSION = 6;

const DB_FILE_NAME = 'library.db';

function getLegacyDbPath() {
  return Platform.select({
    android: `/data/data/com.co3/databases/${DB_FILE_NAME}`,
    ios: `${RNFS.LibraryDirectoryPath}/LocalDatabase/${DB_FILE_NAME}`,
  });
}

function getNitroDbPath() {
  return `${RNFS.DocumentDirectoryPath}/${DB_FILE_NAME}`;
}

async function migrateLegacyDatabaseFileIfNeeded() {
  try {
    const legacyPath = getLegacyDbPath();
    const nitroPath = getNitroDbPath();

    if (await RNFS.exists(nitroPath)) {
      return;
    }

    if (!(await RNFS.exists(legacyPath))) {
      return;
    }

    console.log(`Migrating legacy database from ${legacyPath} to ${nitroPath}`);

    const nitroDir = nitroPath.substring(0, nitroPath.lastIndexOf('/'));
    await RNFS.mkdir(nitroDir);
    await RNFS.copyFile(legacyPath, nitroPath);

    for (const suffix of ['-wal', '-shm']) {
      const legacySidecar = `${legacyPath}${suffix}`;
      const nitroSidecar = `${nitroPath}${suffix}`;
      if (await RNFS.exists(legacySidecar)) {
        await RNFS.copyFile(legacySidecar, nitroSidecar);
      }
    }

    console.log('Legacy database migration complete.');
  } catch (error) {
    console.error('Legacy database migration failed:', error);
  }
}
function toResultSet(raw) {
  if (raw && Array.isArray(raw.results)) {
    return {
      rows: {
        length: raw.results.length,
        item: i => raw.results[i],
        raw: () => raw.results,
      },
      rowsAffected: raw.rowsAffected ?? 0,
      insertId: raw.insertId,
    };
  }
  if (Array.isArray(raw)) {
    return {
      rows: {
        length: raw.length,
        item: i => raw[i],
        raw: () => raw,
      },
      rowsAffected: 0,
      insertId: undefined,
    };
  }
  return {
    rows: {
      length: 0,
      item: () => undefined,
      raw: () => [],
    },
    rowsAffected: raw?.changes ?? 0,
    insertId: raw?.lastInsertRowid,
  };
}

function wrapNitroConnection(nitroDb) {
  return {
    executeSql: async (sql, params = []) => {
      const safeParams = params.map(p => (p === undefined ? null : p));
      const raw = await nitroDb.executeAsync(sql, safeParams);
      return [toResultSet(raw)];
    },
    transaction: async fn => {
      await nitroDb.transaction(async tx => {
        const txShim = {
          executeSql: (sql, params = []) => {
            tx.execute(sql, params);
          },
        };
        await fn(txShim);
      });
    },
    executeBatch: async ops => {
      const commands = ops.map(([query, params = []]) => ({ query, params }));
      const raw = await nitroDb.executeBatchAsync(commands);
      return { rowsAffected: raw?.rowsAffected ?? 0 };
    },
    close: async () => {
      nitroDb.close();
    },
    _nitroDb: nitroDb,
  };
}

// Nitro 9.8.2 的 JS 队列在入队之前抛出这一精确错误，此时 SQL 尚未执行。
function isQueueClosedError(error) {
  return String(error?.message ?? error ?? '') ===
    `Database ${DB_FILE_NAME} is not open. There is no connection to the database.`;
}

let instance = null;

class DatabaseManager {
  constructor() {
    if (!instance) {
      this.db = null;
      this._connection = null;
      this._activeOperations = 0;
      this._drainWaiters = [];
      // DAO 长期持有同一个 facade；底层连接重开后不继续使用旧句柄。
      this._facade = {
        executeSql: (sql, params = []) => this._withConnection(
          'executeSql', [sql, params], /^\s*SELECT\b/i.test(sql),
        ),
        transaction: fn => this._withConnection('transaction', [fn]),
        executeBatch: ops => this._withConnection('executeBatch', [ops]),
        close: () => this.close(),
      };
      instance = this;
    }
    return instance;
  }

  static getInstance() {
    return instance;
  }

  async open() {
    if (this._closePromise) {
      await this._closePromise;
    }
    if (this._openPromise) {
      return this._openPromise;
    }
    if (this._connection) {
      return this._facade;
    }
    this._openPromise = this._doOpen();
    try {
      return await this._openPromise;
    } finally {
      this._openPromise = null;
    }
  }

  async _withConnection(method, args, retryRead = false) {
    for (let attempt = 0; attempt < 2; attempt++) {
      let connection;
      // 检查 close 标记和登记 in-flight 必须在同一个 JS 同步段内。
      while (!connection) {
        await this.open();
        if (this._closePromise) continue;
        connection = this._connection;
        if (connection) this._activeOperations++;
      }
      try {
        return await connection[method](...args);
      } catch (error) {
        if (!isQueueClosedError(error)) throw error;
        diagEvent('db_connection_lost', { stage: method });
        // 所有操作在确认队列关闭后都标记失效；但只读 SELECT 才可自动重试。
        if (this._connection === connection) {
          this._connection = null;
          this.db = null;
        }
        if (!retryRead || attempt !== 0) throw error;
      } finally {
        this._activeOperations--;
        if (this._activeOperations === 0) {
          this._drainWaiters.splice(0).forEach(resolve => resolve());
        }
      }
    }
  }

  async _doOpen() {
    let connection;
    diagEvent('db_open_begin', {});
    try {
      if (Platform.OS === 'ios' || Platform.OS === 'android') {
        await migrateLegacyDatabaseFileIfNeeded();
        connection = wrapNitroConnection(open({ name: DB_FILE_NAME }));
      } else {
        const { ipcRenderer } = window.require('electron');

        connection = {
        executeSql: async (sql, params = []) => {
          const raw = await ipcRenderer.invoke('db:exec', sql, params);
          return [toResultSet(raw)];
        },
        transaction: async fn => {
          const ops = [];
          const tx = {
            executeSql: (sql, params = []) => {
              ops.push({ sql, params });
            },
          };
          fn(tx);
          await ipcRenderer.invoke('db:transaction', ops);
        },
        };
      }

      // 未完成建表/迁移前不把候选连接暴露给并发调用方。
      await this.initializeSchema(connection);
      await this.runMigrations(connection);
      this._connection = connection;
      this.db = this._facade;
      diagEvent('db_open_ready', {});
      return this._facade;
    } catch (error) {
      diagEvent('db_open_fail', { error: String(error?.message ?? error).slice(0, 160) });
      if (connection?.close) {
        try {
          await connection.close();
        } catch (closeError) {
          console.error('Database cleanup after failed open:', closeError);
        }
      }
      throw error;
    }
  }

  async close() {
    if (this._closePromise) {
      return this._closePromise;
    }
    this._closePromise = (async () => {
      if (this._openPromise) {
        await this._openPromise;
      }
      // 不在读写或事务进行中关闭；此期间新操作会在 open() 处等待。
      if (this._activeOperations > 0) {
        await new Promise(resolve => this._drainWaiters.push(resolve));
      }
      const connection = this._connection;
      if (connection?.close) {
        await connection.close();
      }
      this._connection = null;
      this.db = null;
      diagEvent('db_close', {});
    })();
    try {
      await this._closePromise;
    } finally {
      this._closePromise = null;
    }
  }

  async getDatabaseVersion(connection = this.db) {
    try {
      const [results] = await connection.executeSql('PRAGMA user_version;');
      const version = results.rows.item(0).user_version;
      return version === 0 ? 1 : version;
    } catch (error) {
      console.error('Failed to get database version:', error);
      throw error;
    }
  }

  async setDatabaseVersion(version, connection = this.db) {
    await connection.executeSql(`PRAGMA user_version = ${version};`);
  }

  async initializeSchema(connection = this.db) {
    const queries = [
      `CREATE TABLE IF NOT EXISTS works (
                                          id TEXT PRIMARY KEY,
                                          title TEXT NOT NULL,
                                          author TEXT NOT NULL,
                                          kudos INTEGER DEFAULT 0,
                                          hits INTEGER DEFAULT 0,
                                          language TEXT,
                                          updated INTEGER,
                                          bookmarks INTEGER DEFAULT 0,
                                          description TEXT,
                                          descriptionHTML TEXT,
                                          currentChapter INTEGER DEFAULT 1,
                                          chapterCount INTEGER,
                                          rating TEXT DEFAULT 'Not Rated',
                                          category TEXT DEFAULT 'None',
                                          warningStatus TEXT DEFAULT 'NoWarningsApply',
                                          isCompleted INTEGER,
                                          words INTEGER
       );`,
      `CREATE TABLE IF NOT EXISTS chapters (
                                             id INTEGER PRIMARY KEY,
                                             workId TEXT NOT NULL,
                                             number INTEGER NOT NULL,
                                             name TEXT,
                                             date INTEGER,
                                             FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE
        );`,
      `CREATE TABLE IF NOT EXISTS progress_entries (
                                                     workId TEXT NOT NULL,
                                                     chapterID INTEGER NOT NULL,
                                                     progress REAL DEFAULT 0.0,
                                                     PRIMARY KEY (workId, chapterID),
        FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE,
        FOREIGN KEY (chapterID) REFERENCES chapters (id) ON DELETE CASCADE
        );`,
      `CREATE TABLE IF NOT EXISTS tags (
                                         id INTEGER PRIMARY KEY AUTOINCREMENT,
                                         name TEXT UNIQUE NOT NULL
       );`,
      `CREATE TABLE IF NOT EXISTS work_tags (
                                              workId TEXT NOT NULL,
                                              tagId INTEGER NOT NULL,
                                              FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE,
        FOREIGN KEY (tagId) REFERENCES tags (id) ON DELETE CASCADE,
        PRIMARY KEY (workId, tagId)
        );`,
      `CREATE TABLE IF NOT EXISTS warnings (
                                             id INTEGER PRIMARY KEY AUTOINCREMENT,
                                             name TEXT UNIQUE NOT NULL
       );`,
      `CREATE TABLE IF NOT EXISTS work_warnings (
                                                  workId TEXT NOT NULL,
                                                  warningId INTEGER NOT NULL,
                                                  FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE,
        FOREIGN KEY (warningId) REFERENCES warnings (id) ON DELETE CASCADE,
        PRIMARY KEY (workId, warningId)
        );`,
      `CREATE TABLE IF NOT EXISTS history (
                                            id INTEGER PRIMARY KEY AUTOINCREMENT,
                                            workId TEXT NOT NULL,
                                            date INTEGER NOT NULL,
                                            chapter INTEGER NOT NULL,
                                            chapterEnd INTEGER,
                                            FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE
        );`,
      `CREATE TABLE IF NOT EXISTS kudo_history (
                                                 workId TEXT PRIMARY KEY,
                                                 date INTEGER NOT NULL,
                                                 FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE
        );`,
      `CREATE TABLE IF NOT EXISTS settings (
                                             id INTEGER PRIMARY KEY,
                                             theme TEXT DEFAULT 'light',
                                             isIncognitoMode INTEGER DEFAULT 0,
                                             viewMode TEXT DEFAULT 'full',
                                             fontSize REAL DEFAULT 1.0,
                                             useCustomSize INTEGER DEFAULT 0,
                                             font TEXT DEFAULT '',
                                             fontFamily TEXT DEFAULT 'Helvetica',
                                             useCustomFont INTEGER DEFAULT 0
       );`,
      `CREATE TABLE IF NOT EXISTS library (
                                            workId TEXT PRIMARY KEY,
                                            dateAdded INTEGER NOT NULL,
                                            collection TEXT DEFAULT 'default',
                                            readIndex INTEGER DEFAULT 0,
                                            FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE
        );`,
      `CREATE TABLE IF NOT EXISTS updates (
                                            id INTEGER PRIMARY KEY AUTOINCREMENT,
                                            workId TEXT NOT NULL,
                                            chapterNumber INTEGER NOT NULL,
                                            chapterID INTEGER NOT NULL,
                                            date INTEGER NOT NULL,
                                            FOREIGN KEY (workId) REFERENCES works (id) ON DELETE CASCADE,
        FOREIGN KEY (chapterID) REFERENCES chapters (id) ON DELETE CASCADE
        );`,
      `CREATE INDEX IF NOT EXISTS idx_updates_workId ON updates (workId);`,
      `CREATE INDEX IF NOT EXISTS idx_updates_date ON updates (date);`,
      `CREATE INDEX IF NOT EXISTS idx_chapters_workId ON chapters (workId);`,
      `CREATE INDEX IF NOT EXISTS idx_history_workId ON history (workId);`,
      `CREATE INDEX IF NOT EXISTS idx_tags_name ON tags (name);`,
      `CREATE INDEX IF NOT EXISTS idx_warnings_name ON warnings (name);`,
      `CREATE INDEX IF NOT EXISTS idx_progress_workId_chapterId ON progress_entries (workId, chapterID);`,
      `CREATE INDEX IF NOT EXISTS idx_library_readIndex ON library (readIndex);`,
      `CREATE INDEX IF NOT EXISTS idx_library_dateAdded ON library (dateAdded);`,
      `CREATE INDEX IF NOT EXISTS idx_library_collection ON library (collection);`,
    ];

    try {
      for (const query of queries) {
        await connection.executeSql(query);
      }
      const [settingsCheck] = await connection.executeSql(
        'SELECT COUNT(*) as count FROM settings WHERE id = 1',
      );
      if (settingsCheck.rows.item(0).count === 0) {
        await connection.executeSql(
          `INSERT INTO settings (id, theme, isIncognitoMode, viewMode, fontSize, useCustomSize, font, fontFamily, useCustomFont) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
          [1, 'light', 0, 'full', 1.0, 0, '', 'Helvetica', 0],
        );
      }
    } catch (error) {
      console.error('Error initializing schema:', error);
      throw error;
    }
  }

  async runMigrations(connection = this.db) {
    let currentVersion = await this.getDatabaseVersion(connection);

    if (currentVersion < 2) {
      await from1to2(connection);
    }

    if (currentVersion < 3) {
      await from2to3(connection);
    }

    if (currentVersion < 4) {
      await from3to4(connection);
    }

    if (currentVersion < 5) {
      await from4to5(connection);
    }

    if (currentVersion < 6) {
      await from5to6(connection);
    }

    await this.setDatabaseVersion(TARGET_VERSION, connection);
  }
}

export async function exportDb(db) {
  let dbWasOpen = !!db.db;

  try {
    if (db.db) {
      await db.close();
    }

    const dbFileName = 'library.db';
    const exportFileName = 'CO3-Database-Export.db';

    const dbPath = Platform.select({
      android: getNitroDbPath(),
      ios: `${RNFS.LibraryDirectoryPath}/LocalDatabase/${dbFileName}`,
    });

    console.log("nitrodb:", getNitroDbPath());

    const exportPath = Platform.select({
      android: `${RNFS.DownloadDirectoryPath}/${exportFileName}`,
      ios: `${RNFS.DocumentDirectoryPath}/${exportFileName}`,
    });

    const exportDir = Platform.select({
      android: RNFS.DownloadDirectoryPath,
      ios: RNFS.DocumentDirectoryPath,
    });

    await RNFS.mkdir(exportDir, { NSURLIsExcludedFromBackupKey: false });
    await RNFS.copyFile(dbPath, exportPath);

    if (dbWasOpen) {
      await db.open();
    }

    return exportPath;
  } catch (error) {
    console.error('Database export failed:', error);
    if (dbWasOpen) {
      try {
        await db.open();
      } catch (reopenError) {
        console.error('Failed to reopen database:', reopenError);
      }
    }
    throw error;
  }
}

// 清理未被书库、历史或点赞历史引用的作品缓存。
export async function clearUnusedCache(db) {
  try {
    await db.executeSql('PRAGMA foreign_keys = ON;');

    const [result] = await db.executeSql(
      `DELETE FROM works
       WHERE id NOT IN (SELECT workId FROM library)
         AND id NOT IN (SELECT workId FROM history)
         AND id NOT IN (SELECT workId FROM kudo_history)`,
    );

    console.log(`Cleared ${result.rowsAffected} unused work(s) from cache`);
    return result.rowsAffected;
  } catch (error) {
    console.error('Failed to clear unused cache:', error);
    throw error;
  }
}

export { NitroSQLiteError };
export const database = new DatabaseManager();
