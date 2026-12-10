/**
 * How Linear rewrites the issue descriptions and document content it stores.
 * Comment bodies are stored verbatim (observed on Kadoraba). Document content
 * gets the same bullet and link rewrites (observed downstream on
 * `document update`).
 *
 * Only rewrites observed on Kadoraba are modeled; each rule names its
 * observation. Text the rules do not cover is stored unchanged, so a live case
 * exercising new Markdown may still find the fake drifting.
 */

/** Observed: "\uFEFF \r\nAlpha  \r\n\tBeta\n \t" is stored as "Alpha  \n\tBeta". */
function trimWhitespace(text: string): string {
  return text
    .replace(/^\uFEFF/, "")
    .replace(/\r\n?/g, "\n")
    .replace(/^(?:[ \t]*\n)+/, "")
    .replace(/\s+$/, "")
}

/** Observed: "(https://example.com/反馈)" is stored as "(<https://example.com/%E5%8F%8D%E9%A6%88>)". */
function rewriteLinks(line: string): string {
  return line.replace(/\]\(([^)<>\s]+)\)/g, (_, url: string) => {
    const encoded = url.replace(
      /[^\p{ASCII}]/gu,
      (char) => encodeURIComponent(char),
    )
    return `](<${encoded}>)`
  })
}

/**
 * Observed (jihuanshe workspace): "**黑名单（`2015`）**" is stored as
 * "**黑名单（**`2015`**）**": bold text stops around inline code. Modeled only
 * for a bold run on one line, outside indented code; code spans (also across
 * lines) and links stay as written.
 */
function splitBoldAroundCode(lines: string[]): string[] {
  const code = lines.map((line) => /^(?: {4}|\t)/.test(line))
  const text = lines.map((line, i) => code[i] ? "" : line).join("\n")
  const protectedParts: string[] = []
  const masked = proseRanges(text).map((part) => {
    if (part.prose) return part.text
    protectedParts.push(part.text)
    return `\0${protectedParts.length - 1}\0`
  }).join("")
  const isCode = (index: string) => protectedParts[Number(index)][0] === "`"
  const split = masked.replace(
    /\*\*([^*\n]*?)\*\*/g,
    (bold, inner: string) => {
      const pieces = inner.split(/(\0\d+\0)/)
      if (
        !pieces.some((piece) =>
          /^\0(\d+)\0$/.test(piece) && isCode(piece.slice(1, -1))
        )
      ) {
        return bold
      }
      const out: string[] = []
      let run = ""
      const flush = () => {
        const text = run.trim()
        if (text !== "") {
          const [before] = /^\s*/.exec(run)!
          const [after] = /\s*$/.exec(run)!
          out.push(`${before}**${text}**${after}`)
        } else out.push(run)
        run = ""
      }
      for (const piece of pieces) {
        const index = /^\0(\d+)\0$/.exec(piece)?.[1]
        if (index != null && isCode(index)) {
          flush()
          out.push(piece)
        } else run += piece
      }
      flush()
      return out.join("")
    },
  ).replace(/\0(\d+)\0/g, (_, index: string) => protectedParts[Number(index)])
    .split("\n")
  return lines.map((line, i) => code[i] ? line : split[i])
}

const BARE_HOST =
  /(^|\s)((?:[a-z0-9-]+\.)+(?:com|cn|net|org|io))(?=$|[\s,;!)]|[.?:](?:$|\s))/g
const LINK_OR_AUTOLINK = /^(?:!?\[[^\]]*\]\([^)]*\)|<[^>\s]*>)/

/** Split text into prose and protected ranges: code spans and links. */
function proseRanges(text: string): { prose: boolean; text: string }[] {
  const parts: { prose: boolean; text: string }[] = []
  let prose = ""
  let index = 0
  const protect = (end: number) => {
    if (prose) parts.push({ prose: true, text: prose })
    parts.push({ prose: false, text: text.slice(index, end) })
    prose = ""
    index = end
  }
  while (index < text.length) {
    if (text[index] === "`") {
      const run = /^`+/.exec(text.slice(index))![0]
      // A code span closes at the next backtick run of the same length.
      const closing = new RegExp(`(?<!\`)${run}(?!\`)`, "g")
      closing.lastIndex = index + run.length
      const close = closing.exec(text)
      if (close != null) {
        protect(close.index + run.length)
        continue
      }
      prose += run
      index += run.length
      continue
    }
    const link = LINK_OR_AUTOLINK.exec(text.slice(index))
    if (link != null) {
      protect(index + link[0].length)
      continue
    }
    prose += text[index]
    index++
  }
  if (prose) parts.push({ prose: true, text: prose })
  return parts
}

/**
 * Observed (jihuanshe workspace): a bare "notes.jihuanshe.com" is stored as
 * "[notes.jihuanshe.com](<http://notes.jihuanshe.com>)". Modeled only for
 * whitespace-delimited host names on a few common top-level domains in prose
 * (a host followed by a path, query, fragment or port is left alone):
 * indented code lines, code spans (also across lines) and existing links stay
 * unchanged.
 */
function linkBareDomains(lines: string[]): string[] {
  const code = lines.map((line) => /^(?: {4}|\t)/.test(line))
  const text = lines.map((line, i) => code[i] ? "" : line).join("\n")
  const linked = proseRanges(text).map((part) =>
    part.prose
      ? part.text.replace(
        BARE_HOST,
        (_, before: string, host: string) =>
          `${before}[${host}](<http://${host}>)`,
      )
      : part.text
  ).join("").split("\n")
  return lines.map((line, i) => code[i] ? line : linked[i])
}

const PROFILE_URL =
  "https://linear\\.app/[A-Za-z0-9_-]+/profiles/([A-Za-z0-9_.-]*[A-Za-z0-9_-])"
const PROFILE_LINK = new RegExp(`^\\[[^\\]]*\\]\\(${PROFILE_URL}\\)$`)
const BARE_PROFILE = new RegExp(
  `(^|\\s)${PROFILE_URL}(?=$|[\\s,;!)]|[.?:](?:$|\\s))`,
  "g",
)

/**
 * Observed (jihuanshe workspace, `document update`): a profile URL, bare or as
 * a link with any label, is stored as a mention: "见
 * https://linear.app/jihuanshe/profiles/alex 处理" becomes "见 @alex 处理" and
 * "请[朱思远](https://linear.app/jihuanshe/profiles/zhusiyuan)看" becomes
 * "请@zhusiyuan看". Modeled for whitespace-delimited bare URLs and titleless
 * links in prose; indented code lines and code spans stay unchanged.
 */
function mentionProfiles(lines: string[]): string[] {
  const code = lines.map((line) => /^(?: {4}|\t)/.test(line))
  const text = lines.map((line, i) => code[i] ? "" : line).join("\n")
  const mentioned = proseRanges(text).map((part) => {
    if (part.prose) {
      return part.text.replace(
        BARE_PROFILE,
        (_, before: string, handle: string) => `${before}@${handle}`,
      )
    }
    const link = PROFILE_LINK.exec(part.text)
    return link == null ? part.text : `@${link[1]}`
  }).join("").split("\n")
  return lines.map((line, i) => code[i] ? line : mentioned[i])
}

const BULLET = /^(\s*)([-+*]) (.*)$/

/**
 * Observed: "- a\n\n+ b" (two lists, since the marker changes) is stored as
 * "* a\n\n\n* b": bullets become "*", and adjacent lists stay apart by an
 * extra blank line.
 *
 * Observed (jihuanshe workspace, `document update`): "- a\n  > q\n- c" is
 * stored as "* a\n\n  > q\n* c": a blank line goes before a blockquote nested
 * right under a bullet line. Modeled only for that directly following line.
 */
function rewriteLists(lines: string[]): string[] {
  const out: string[] = []
  let lastMarker: string | undefined
  for (const line of lines) {
    const bullet = BULLET.exec(line)
    if (bullet == null) {
      if (/^\s+>/.test(line) && BULLET.test(out.at(-1) ?? "")) out.push("")
      if (line.trim() !== "") lastMarker = undefined
      out.push(line)
      continue
    }
    const [, indent, marker, rest] = bullet
    if (indent === "" && lastMarker != null && marker !== lastMarker) {
      while (out.length > 0 && out.at(-1)!.trim() === "") out.pop()
      out.push("", "")
    }
    if (indent === "") lastMarker = marker
    out.push(`${indent}* ${rest}`)
  }
  return out
}

export function normalizeLinearMarkdown(text: string): string {
  const lines = trimWhitespace(text).split("\n")
  const out: string[] = []
  let block: string[] = []
  let fenced = false
  const flush = () => {
    out.push(
      ...linkBareDomains(
        splitBoldAroundCode(mentionProfiles(rewriteLists(block))).map(
          rewriteLinks,
        ),
      ),
    )
    block = []
  }
  for (const line of lines) {
    if (/^\s*(```|~~~)/.test(line)) {
      if (!fenced) flush()
      fenced = !fenced
      out.push(line)
      continue
    }
    if (fenced) out.push(line)
    else block.push(line)
  }
  flush()
  return out.join("\n")
}
