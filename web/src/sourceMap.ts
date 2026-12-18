// Source-map conversions between DOM string offsets and Markdown source bytes.
// This is the single place in the client where browser string offsets are
// converted to and from UTF-8 source byte offsets.

export interface Run {
  rStart: number;
  rEnd: number;
  sStart: number;
  sEnd: number;
}

export interface Leaf {
  id: string;
  block: string;
  srcStart: number;
  srcEnd: number;
  text: string;
  runs: Run[];
}

export interface Block {
  id: string;
  kind: string;
  srcStart: number;
  srcEnd: number;
  headingPath: string[];
  contexts?: string[];
  index: number;
}

export interface OutlineEntry {
  level: number;
  text: string;
  id: string;
  srcStart: number;
  srcEnd: number;
}

export interface SourceMap {
  leaves: Leaf[];
  blocks: Block[];
  outline: OutlineEntry[];
}

export interface ResolvedSelection {
  start: number;
  end: number;
}

const textEncoder = new TextEncoder();
const utf8LenCache = new Map<Leaf, number>();

function codePointUtf8Len(cp: number): number {
  if (cp < 0x80) return 1;
  if (cp < 0x800) return 2;
  if (cp < 0x10000) return 3;
  return 4;
}

export function utf8ByteLength(text: string): number {
  return textEncoder.encode(text).length;
}

function leafUtf8Length(leaf: Leaf): number {
  let n = utf8LenCache.get(leaf);
  if (n === undefined) {
    n = utf8ByteLength(leaf.text);
    utf8LenCache.set(leaf, n);
  }
  return n;
}

/** Convert a JS/UTF-16 offset within a string to a UTF-8 byte offset. */
export function jsOffsetToUtf8Byte(text: string, jsOffset: number): number {
  const target = Math.max(0, Math.min(jsOffset, text.length));
  let js = 0;
  let bytes = 0;
  for (const ch of text) {
    if (js >= target) break;
    const len = ch.length;
    if (js + len > target) break; // offset inside a surrogate pair
    bytes += codePointUtf8Len(ch.codePointAt(0)!);
    js += len;
  }
  return bytes;
}

/** Convert a UTF-8 byte offset within a string to a JS/UTF-16 offset. */
export function utf8ByteToJsOffset(text: string, byteOffset: number): number {
  const target = Math.max(0, byteOffset);
  let js = 0;
  let bytes = 0;
  for (const ch of text) {
    if (bytes >= target) break;
    const len = codePointUtf8Len(ch.codePointAt(0)!);
    if (bytes + len > target) break;
    bytes += len;
    js += ch.length;
  }
  return js;
}

function interpolate(x: number, inA: number, inB: number, outA: number, outB: number): number {
  if (inB === inA) return outA;
  const off = x - inA;
  const ratio = (outB - outA) / (inB - inA);
  return Math.max(outA, Math.min(outB, outA + Math.round(off * ratio)));
}

export function renderedByteToSource(leaf: Leaf, rByte: number, preferEnd: boolean): number {
  const total = leafUtf8Length(leaf);
  const r = Math.max(0, Math.min(rByte, total));
  if (leaf.runs.length === 0) return leaf.srcStart;
  for (let i = 0; i < leaf.runs.length; i++) {
    const run = leaf.runs[i];
    if (r > run.rStart && r < run.rEnd) {
      return interpolate(r, run.rStart, run.rEnd, run.sStart, run.sEnd);
    }
    if (r === run.rStart) {
      if (!preferEnd) return run.sStart;
      // End at the start of a run belongs to the end of the previous run.
      return i > 0 ? leaf.runs[i - 1].sEnd : run.sStart;
    }
    if (r === run.rEnd) {
      if (preferEnd) return run.sEnd;
      return i + 1 < leaf.runs.length ? leaf.runs[i + 1].sStart : run.sEnd;
    }
  }
  return r <= 0 ? leaf.srcStart : leaf.srcEnd;
}

export function leafOffsetToSource(leaf: Leaf, jsOffset: number, preferEnd: boolean): number {
  const rByte = jsOffsetToUtf8Byte(leaf.text, jsOffset);
  return renderedByteToSource(leaf, rByte, preferEnd);
}

export function sourceToRenderedByte(leaf: Leaf, srcByte: number, preferEnd: boolean): number {
  if (leaf.runs.length === 0) return 0;
  if (srcByte <= leaf.runs[0].sStart) return leaf.runs[0].rStart;
  const last = leaf.runs[leaf.runs.length - 1];
  if (srcByte >= last.sEnd) return last.rEnd;
  for (let i = 0; i < leaf.runs.length; i++) {
    const run = leaf.runs[i];
    if (srcByte < run.sStart) return run.rStart;
    if (srcByte === run.sStart) return run.rStart;
    if (srcByte > run.sStart && srcByte < run.sEnd) {
      return interpolate(srcByte, run.sStart, run.sEnd, run.rStart, run.rEnd);
    }
    if (srcByte === run.sEnd) {
      if (preferEnd) return run.rEnd;
      // For a start at the end of a run, continue into the next run.
      if (i + 1 < leaf.runs.length && leaf.runs[i + 1].sStart === srcByte) continue;
      return run.rEnd;
    }
  }
  return last.rEnd;
}

export interface LeafTextPoint {
  leaf: Leaf;
  jsOffset: number;
}

interface DomContext {
  article: HTMLElement;
  map: SourceMap;
  leavesById: Map<string, Leaf>;
  blocksById: Map<string, Block>;
  spansById: Map<string, HTMLElement>;
}

function makeContext(article: HTMLElement, map: SourceMap): DomContext {
  const leavesById = new Map<string, Leaf>();
  for (const l of map.leaves) leavesById.set(l.id, l);
  const blocksById = new Map<string, Block>();
  for (const b of map.blocks) blocksById.set(b.id, b);
  const spansById = new Map<string, HTMLElement>();
  article.querySelectorAll<HTMLElement>('[data-leaf]').forEach((el) => {
    const id = el.dataset.leaf;
    if (id) spansById.set(id, el);
  });
  return { article, map, leavesById, blocksById, spansById };
}

function offsetWithinSpan(span: HTMLElement, node: Node, offset: number): number {
  if (span === node) {
    // Offset is a child index.
    let len = 0;
    let idx = 0;
    for (const child of Array.from(span.childNodes)) {
      if (idx >= offset) break;
      if (child.nodeType === Node.TEXT_NODE) len += (child as Text).data.length;
      else len += (child.textContent || '').length;
      idx++;
    }
    return len;
  }
  // Point inside a descendant text node/element.
  const walker = document.createTreeWalker(span, NodeFilter.SHOW_TEXT);
  let len = 0;
  let n = walker.nextNode();
  while (n) {
    if (n === node) return len + offset;
    len += (n as Text).data.length;
    n = walker.nextNode();
  }
  // Endpoint was an element node inside the span; use a Range measurement.
  try {
    const r = document.createRange();
    r.selectNodeContents(span);
    r.setEnd(node, offset);
    return r.toString().length;
  } catch {
    return len;
  }
}

function firstTextNode(el: HTMLElement | null): Text | null {
  if (!el) return null;
  const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
  return walker.nextNode() as Text | null;
}

function endpointToLeaf(article: HTMLElement, map: SourceMap, node: Node, offset: number, isEnd: boolean): LeafTextPoint | null {
  const ctx = makeContext(article, map);
  const element: Element | null = node.nodeType === Node.TEXT_NODE ? node.parentElement : (node as Element);
  const inside = element ? (element.closest('[data-leaf]') as HTMLElement | null) : null;
  if (inside && article.contains(inside)) {
    const leaf = inside.dataset.leaf ? ctx.leavesById.get(inside.dataset.leaf) : undefined;
    if (leaf) {
      return { leaf, jsOffset: offsetWithinSpan(inside, node, offset) };
    }
  }
  // Endpoint sits in formatting whitespace or generated text between leaves.
  // Find the nearest leaf span in DOM order.
  const spans = Array.from(article.querySelectorAll<HTMLElement>('[data-leaf]'));
  let before: HTMLElement | null = null;
  let after: HTMLElement | null = null;
  const refNode = node.nodeType === Node.TEXT_NODE ? node : node;
  for (const sp of spans) {
    if (sp === refNode || sp.contains(refNode)) continue;
    const pos = sp.compareDocumentPosition(refNode);
    if (pos & Node.DOCUMENT_POSITION_FOLLOWING) {
      // refNode follows sp, so sp is before the point.
      before = sp;
    } else if (pos & Node.DOCUMENT_POSITION_PRECEDING) {
      if (!after) after = sp;
    }
  }
  const chosen = isEnd ? before || after : after || before;
  if (!chosen) return null;
  const leaf = chosen.dataset.leaf ? ctx.leavesById.get(chosen.dataset.leaf) : undefined;
  if (!leaf) return null;
  const atEnd = chosen === before && (isEnd || !after);
  return { leaf, jsOffset: atEnd ? leaf.text.length : 0 };
}

/** Resolve a browser Range to a Markdown source byte range. */
export function selectionToSource(article: HTMLElement, map: SourceMap, range: Range): ResolvedSelection | null {
  if (range.collapsed) return null;
  const ctx = makeContext(article, map);
  const s = endpointToLeaf(article, map, range.startContainer, range.startOffset, false);
  const e = endpointToLeaf(article, map, range.endContainer, range.endOffset, true);
  if (!s || !e) return null;
  const startSrc = leafOffsetToSource(s.leaf, s.jsOffset, false);
  const endSrc = leafOffsetToSource(e.leaf, e.jsOffset, true);
  if (s.leaf.block && e.leaf.block && s.leaf.block !== e.leaf.block) {
    const bs = ctx.blocksById.get(s.leaf.block);
    const be = ctx.blocksById.get(e.leaf.block);
    if (bs && be) {
      if (bs.index <= be.index) return { start: bs.srcStart, end: be.srcEnd };
      return { start: be.srcStart, end: bs.srcEnd };
    }
  }
  if (endSrc <= startSrc) return null;
  return { start: startSrc, end: endSrc };
}

/** Resolve a DOM point (node, offset) to a source byte offset. */
export function pointToSource(article: HTMLElement, map: SourceMap, node: Node, offset: number): number | null {
  const p = endpointToLeaf(article, map, node, offset, false);
  if (!p) return null;
  return leafOffsetToSource(p.leaf, p.jsOffset, false);
}

/** Build DOM Ranges covering a source byte range (one per intersecting leaf). */
export function sourceRangeToDomRanges(article: HTMLElement, map: SourceMap, start: number, end: number): Range[] {
  const ctx = makeContext(article, map);
  const out: Range[] = [];
  if (end <= start) return out;
  for (const leaf of map.leaves) {
    if (leaf.srcEnd <= start || leaf.srcStart >= end) continue;
    const localStart = Math.max(start, leaf.srcStart);
    const localEnd = Math.min(end, leaf.srcEnd);
    if (localEnd <= localStart) continue;
    const rStart = sourceToRenderedByte(leaf, localStart, false);
    const rEnd = sourceToRenderedByte(leaf, localEnd, true);
    if (rEnd <= rStart) continue;
    const jsStart = utf8ByteToJsOffset(leaf.text, rStart);
    const jsEnd = utf8ByteToJsOffset(leaf.text, rEnd);
    if (jsEnd <= jsStart) continue;
    const span = ctx.spansById.get(leaf.id);
    const tn = firstTextNode(span || null);
    if (!tn) continue;
    const range = document.createRange();
    const len = tn.data.length;
    const a = Math.max(0, Math.min(jsStart, len));
    const b = Math.max(0, Math.min(jsEnd, len));
    if (b <= a) continue;
    range.setStart(tn, a);
    range.setEnd(tn, b);
    out.push(range);
  }
  return out;
}
