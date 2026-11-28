import { mkdirSync } from "node:fs"
import { dirname } from "node:path"
import { DatabaseSync } from "node:sqlite"

function jsonValue(value, path = new Set()) {
  if (value === null || typeof value === "string" || typeof value === "boolean" || Number.isFinite(value)) return
  if (typeof value !== "object" || path.has(value) ||
      ![Object.prototype, Array.prototype, null].includes(Object.getPrototypeOf(value))) {
    throw new TypeError("Automation objects only accept JSON values")
  }
  path.add(value)
  for (const item of Array.isArray(value) ? value : Object.values(value)) jsonValue(item, path)
  path.delete(value)
}

export function openObjects(filename = "/var/lib/sandbox-automation/objects.sqlite") {
  mkdirSync(dirname(filename), { mode: 0o700, recursive: true })
  const db = new DatabaseSync(filename)
  db.exec(`PRAGMA busy_timeout=3000;
    CREATE TABLE IF NOT EXISTS objects (
      name TEXT PRIMARY KEY, revision INTEGER NOT NULL, body TEXT NOT NULL CHECK(json_valid(body))
    )`)
  const read = db.prepare("SELECT revision, body FROM objects WHERE name=?")
  const store = db.prepare(`INSERT INTO objects(name, revision, body) VALUES(?, 1, ?)
    ON CONFLICT(name) DO UPDATE SET revision=revision+1, body=excluded.body
    WHERE revision=?`)
  return {
    close: () => db.close(),
    object(name) {
      if (typeof name !== "string" || !/^[\p{L}\p{N}][\p{L}\p{N}_. -]{0,127}$/u.test(name)) {
        throw new TypeError("Invalid durable object name")
      }
      let observed = read.get(name)?.revision ?? 0
      const snapshot = () => {
        const row = read.get(name)
        observed = row?.revision ?? 0
        return row ? JSON.parse(row.body) : {}
      }
      const write = (key, value, remove) => {
        if (typeof key !== "string" || key.length > 512) throw new TypeError("Invalid object property")
        if (!remove) jsonValue(value)
        db.exec("BEGIN IMMEDIATE")
        try {
          const row = read.get(name)
          if ((row?.revision ?? 0) !== observed) {
            throw Object.assign(new Error(`Durable object ${name} changed at revision ${row?.revision ?? 0}`), {
              code: "OBJECT_REVISION_CONFLICT", revision: row?.revision ?? 0,
            })
          }
          const body = Object.assign(Object.create(null), row ? JSON.parse(row.body) : {})
          if (remove) delete body[key]
          else body[key] = value
          const encoded = JSON.stringify(body)
          if (Buffer.byteLength(encoded) > 1 << 20) throw new RangeError("Durable object exceeds 1 MiB")
          store.run(name, encoded, observed)
          db.exec("COMMIT")
          observed++
          return true
        } catch (error) {
          db.exec("ROLLBACK")
          throw error
        }
      }
      return new Proxy(Object.create(null), {
        get: (_, key) => {
          const body = snapshot()
          return Object.hasOwn(body, key) ? body[key] : undefined
        },
        set: (_, key, value) => write(key, value, false),
        deleteProperty: (_, key) => write(key, undefined, true),
        ownKeys: () => Object.keys(snapshot()),
        has: (_, key) => Object.hasOwn(snapshot(), key),
        getOwnPropertyDescriptor: (_, key) => {
          const body = snapshot()
          if (Object.hasOwn(body, key)) return { writable: true, enumerable: true, configurable: true, value: body[key] }
        },
        defineProperty: () => false,
        setPrototypeOf: () => false,
        preventExtensions: () => false,
      })
    },
  }
}
