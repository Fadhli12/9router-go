/**
 * client.ts re-exports types from ./types through an explicit list, and that
 * list is easy to forget when a type is added: bun compiles the Svelte import
 * fine because types are erased, so the omission surfaces only in
 * `make vet-svelte` as "Cannot find name". This companion pins the invariant
 * for every .svelte file: each name a component imports from the client module
 * must be exported there (locally, through the type list, or by ./runtime).
 */

import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'bun:test'

const SRC = join(import.meta.dirname, '..')
const CLIENT = join(SRC, 'api', 'client.ts')
const RUNTIME = join(SRC, 'api', 'runtime.ts')

/** Collect declaration and re-export names from one module's source. */
function collectExportedNames(source: string, into: Set<string>): void {
  for (const match of source.matchAll(
    /export\s+(?:async\s+)?(?:interface|type|const|function|class|enum|let|var)\s+([A-Za-z_$][\w$]*)/g,
  )) {
    into.add(match[1])
  }
  for (const match of source.matchAll(/export\s+(?:type\s+)?\{([^}]*)\}/g)) {
    for (const entry of match[1].split(',')) {
      const name = entry
        .trim()
        .replace(/^type\s+/, '')
        .split(/\s+as\s+/)
        .pop()
        ?.trim()
      if (name) into.add(name)
    }
  }
}

/** Every name the client module makes importable. */
function clientExports(): Set<string> {
  const names = new Set<string>()
  collectExportedNames(readFileSync(CLIENT, 'utf8'), names)
  collectExportedNames(readFileSync(RUNTIME, 'utf8'), names)
  return names
}

function svelteFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const path = join(dir, entry.name)
    if (entry.isDirectory()) return svelteFiles(path)
    return entry.name.endsWith('.svelte') ? [path] : []
  })
}

/** Named imports that a component takes from the client module. */
function clientImports(source: string): string[] {
  const names: string[] = []
  for (const match of source.matchAll(/import\s+(?:type\s+)?\{([^}]*)\}\s+from\s+['"]([^'"]+)['"]/g)) {
    const spec = match[2]
    const targetsClient =
      /(?:^|\/)api\/client(?:\.ts)?$/.test(spec) || /^\.\/client(?:\.ts)?$/.test(spec)
    if (!targetsClient) continue
    for (const entry of match[1].split(',')) {
      const name = entry
        .trim()
        .replace(/^type\s+/, '')
        .split(/\s+as\s+/)[0]
        ?.trim()
      if (name) names.push(name)
    }
  }
  return names
}

describe('api/client barrel', () => {
  it('exports every name a Svelte component imports from it', () => {
    const available = clientExports()
    const missing: string[] = []
    for (const file of svelteFiles(SRC)) {
      for (const name of clientImports(readFileSync(file, 'utf8'))) {
        if (!available.has(name)) missing.push(`${name} (${file.slice(SRC.length + 1)})`)
      }
    }
    expect(missing).toEqual([])
  })
})
