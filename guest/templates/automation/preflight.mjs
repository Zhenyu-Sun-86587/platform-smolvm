import { createHash } from "node:crypto"
import { readFileSync, realpathSync, statSync } from "node:fs"
import { dirname, isAbsolute, relative, resolve } from "node:path"
import ts from "typescript"
import { sanitizeAutomationSource } from "@sandbox-platform/automation/redact"

const projectPackage = "@sandbox-platform/automation"
export const machineToolkitPrefix = "@sandbox-platform/tools/"
const hostOptions = {
  allowJs: true,
  noLib: true,
  noEmit: true,
  types: [],
  module: ts.ModuleKind.ESNext,
  moduleResolution: ts.ModuleResolutionKind.Bundler,
  allowImportingTsExtensions: true,
}
const extendsTS = [".ts", ".mts", ".cts", ".tsx", ".js", ".mjs", ".cjs", ".jsx", ".json"]
const maxGraphBytes = 8 << 20
const descriptionBytes = 64 << 10

export function resolveLocal(filename) {
  const alternatives = [filename]
  const extension = /^(.*)(\.[cm]?js|\.jsx)$/.exec(filename)
  if (extension) alternatives.push(...[".ts", ".mts", ".cts", ".tsx"].map(ext => extension[1] + ext))
  alternatives.push(...extendsTS.map(ext => filename + ext), ...extendsTS.map(ext => resolve(filename, "index" + ext)))
  for (const path of alternatives) {
    try {
      if (statSync(path).isFile()) return realpathSync(path)
    } catch (error) {
      if (!["ENOENT", "ENOTDIR"].includes(error.code)) throw error
    }
  }
}

function location(node) {
  const file = node.getSourceFile()
  const { line, character } = file.getLineAndCharacterOfPosition(node.getStart(file))
  return `${file.fileName}:${line + 1}:${character + 1}`
}

function literal(node) {
  return node && ts.isStringLiteralLike(node) ? node.text : undefined
}

function moduleImport(node) {
  for (let parent = node.parent; parent; parent = parent.parent) {
    if (ts.isImportDeclaration(parent)) return parent
  }
}

export function preflight(filename) {
  if (!isAbsolute(filename) || !filename.endsWith(".run.ts")) throw new TypeError("Use the absolute Guest path to a .run.ts file")
  const entry = realpathSync(filename)
  const files = new Map()
  const machineToolkits = new Set()
  let bytes = 0
  const visitFile = path => {
    if (files.has(path)) return
    bytes += statSync(path).size
    if (files.size >= 256 || bytes > maxGraphBytes) throw new RangeError("Automation import graph exceeds 256 files or 8 MiB")
    const content = readFileSync(path, "utf8")
    const sf = ts.createSourceFile(path, content, ts.ScriptTarget.ESNext, true)
    files.set(path, { sf, content })
    for (const problem of sf.parseDiagnostics ?? []) {
      const where = sf.getLineAndCharacterOfPosition(problem.start ?? 0)
      throw new SyntaxError(`${path}:${where.line + 1}:${where.character + 1}: ${ts.flattenDiagnosticMessageText(problem.messageText, " ")}`)
    }
    const imports = node => {
      let value
      if ((ts.isImportDeclaration(node) || ts.isExportDeclaration(node)) && !node.importClause?.isTypeOnly && !node.isTypeOnly) {
        value = node.moduleSpecifier
      } else if (ts.isCallExpression(node) && (node.expression.kind === ts.SyntaxKind.ImportKeyword ||
            (ts.isIdentifier(node.expression) && node.expression.text === "require"))) {
        value = node.arguments[0]
      } else if (ts.isImportEqualsDeclaration(node) && ts.isExternalModuleReference(node.moduleReference)) {
        value = node.moduleReference.expression
      }
      const specifier = literal(value)
      if (specifier?.startsWith(machineToolkitPrefix)) {
        const toolkit = specifier.slice(machineToolkitPrefix.length)
        if (!/^[a-z][a-z0-9_]{0,63}$/.test(toolkit)) throw new Error(`${location(value)}: tool package imports require an app slug`)
        machineToolkits.add(toolkit)
        if (machineToolkits.size > 64) throw new RangeError("Automation can import at most 64 app toolkits")
      }
      if (specifier?.startsWith("./") || specifier?.startsWith("../")) {
        const found = resolveLocal(resolve(dirname(path), specifier))
        if (!found) throw new Error(`${location(value)}: unresolved local import ${specifier}`)
        visitFile(found)
      }
      ts.forEachChild(node, imports)
    }
    ts.forEachChild(sf, imports)
  }
  visitFile(entry)

  const host = ts.createCompilerHost(hostOptions)
  host.getSourceFile = path => files.get(path)?.sf
  host.resolveModuleNames = (specifiers, containing) => specifiers.map(spec => {
    if (!spec.startsWith("./") && !spec.startsWith("../")) return
    const resolvedFileName = resolveLocal(resolve(dirname(containing), spec))
    if (!files.has(resolvedFileName)) return
    const ext = extendsTS.find(ext => resolvedFileName.endsWith(ext))
    return { resolvedFileName, extension: ext }
  })
  const program = ts.createProgram([...files.keys()], hostOptions, host)
  const checker = program.getTypeChecker()

  function marker(node) {
    if (ts.isPropertyAccessExpression(node)) {
      const namespace = checker.getSymbolAtLocation(node.expression)?.declarations?.[0]
      if (namespace && ts.isNamespaceImport(namespace) && literal(moduleImport(namespace)?.moduleSpecifier) === projectPackage) {
        return node.name.text
      }
    }
    const declaration = checker.getSymbolAtLocation(node)?.declarations?.[0]
    if (declaration && ts.isImportSpecifier(declaration) && literal(moduleImport(declaration)?.moduleSpecifier) === projectPackage) {
      return (declaration.propertyName ?? declaration.name).text
    }
  }

  function scopedTarget(expr, seen = new Set()) {
    if (!expr || seen.has(expr)) return
    seen.add(expr)
    if (ts.isPropertyAccessExpression(expr) && expr.name.text === "scoped" ||
        ts.isElementAccessExpression(expr) && literal(expr.argumentExpression) === "scoped") {
      return expr.expression
    }
    if (ts.isIdentifier(expr)) {
      for (const declaration of checker.getSymbolAtLocation(expr)?.declarations ?? []) {
        if (ts.isVariableDeclaration(declaration)) return scopedTarget(declaration.initializer, seen)
        if (ts.isBindingElement(declaration) && ts.isVariableDeclaration(declaration.parent.parent) &&
            (declaration.propertyName ?? declaration.name).getText() === "scoped") {
          return declaration.parent.parent.initializer
        }
      }
    }
  }

  function account(expr, seen = new Set()) {
    if (!expr || seen.has(expr)) return
    seen.add(expr)
    if (ts.isParenthesizedExpression(expr) || ts.isAsExpression(expr) || ts.isNonNullExpression(expr) || ts.isSatisfiesExpression(expr)) {
      return account(expr.expression, seen)
    }
    if (ts.isCallExpression(expr)) {
      if (["toolkit", "defineToolkit"].includes(marker(expr.expression))) {
        const toolkit = literal(expr.arguments[0])
        if (!toolkit || !/^[a-z][a-z0-9_]{0,63}$/.test(toolkit)) throw new Error(`${location(expr)}: toolkit name must be a literal provider slug`)
        return { toolkit }
      }
      const scope = scopedTarget(expr.expression)
      if (scope) {
        const owner = account(scope, seen)
        if (!owner) return
        const alias = literal(expr.arguments[0])
        if (!alias || !/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$/.test(alias)) {
          throw new Error(`${location(expr)}: scoped account alias must be a literal so authorization can be checked before execution`)
        }
        return { toolkit: owner.toolkit, alias }
      }
      return
    }
    if (!ts.isIdentifier(expr) && !ts.isPropertyAccessExpression(expr)) return
    let symbol = checker.getSymbolAtLocation(ts.isPropertyAccessExpression(expr) ? expr.name : expr)
    if (symbol?.flags & ts.SymbolFlags.Alias) symbol = checker.getAliasedSymbol(symbol)
    for (const declaration of symbol?.declarations ?? []) {
      if (ts.isVariableDeclaration(declaration)) return account(declaration.initializer, seen)
      if (ts.isExportAssignment(declaration)) return account(declaration.expression, seen)
    }
  }

  const bindings = new Map()
  const add = value => {
    if (value) bindings.set(`${value.toolkit}:${value.alias ?? ""}`, value)
  }
  const visit = node => {
    if (ts.isPropertyAccessExpression(node) || ts.isElementAccessExpression(node)) {
      const property = ts.isPropertyAccessExpression(node) ? node.name.text : literal(node.argumentExpression)
      if (property !== "scoped" && property !== "events") add(account(node.expression))
    }
    if (ts.isCallExpression(node) && scopedTarget(node.expression)) add(account(node))
    if (ts.isBindingElement(node) && ts.isVariableDeclaration(node.parent.parent)) {
      const property = node.propertyName?.getText() ?? node.name.getText()
      if (property !== "scoped" && property !== "events") add(account(node.parent.parent.initializer))
    }
    ts.forEachChild(node, visit)
  }
  for (const { sf } of files.values()) ts.forEachChild(sf, visit)

  const digest = createHash("sha256")
  const selected = []
  let remaining = descriptionBytes, truncated = false
  for (const [path, { content }] of [...files].sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)) {
    const name = relative(dirname(entry), path)
    digest.update(`${Buffer.byteLength(name)}:`).update(name).update(`${Buffer.byteLength(content)}:`).update(content)
    const safe = sanitizeAutomationSource(content)
    const budget = remaining - Buffer.byteLength(name) - 32
    if (budget <= 0) {
      truncated = true
      continue
    }
    const buf = Buffer.from(safe)
    if (buf.length > budget) truncated = true
    const contentLimit = buf.subarray(0, budget).toString()
    selected.push({ path: name, content: contentLimit })
    remaining -= Buffer.byteLength(contentLimit) + Buffer.byteLength(name) + 32
  }
  const sourceHash = digest.digest("hex")
  return {
    source_hash: sourceHash,
    machine_toolkits: [...machineToolkits].sort(),
    bindings: [...bindings].sort().map(([, value]) => value),
    source: { entry: relative(dirname(entry), entry), source_hash: sourceHash, files: selected, truncated },
  }
}
