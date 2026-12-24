import type { HierarchyRectangularNode } from "d3-hierarchy";
import type { Entry } from "./entry.ts";
import { hierarchy, treemapSquarify } from "d3-hierarchy";
import { PADDING, TOP_PADDING } from "./const.ts";

// Tiny rectangles remain part of their parent's area. Zooming recalculates
// the partition; the selected parent's item browser also exposes every child.
export const MIN_TILE_AREA = 256;
const MIN_TILE_SIDE = 4;
const MIN_EXPAND_AREA = 1024;

type ViewportNode = HierarchyRectangularNode<Entry> & { value: number };

interface Rect {
  x0: number;
  y0: number;
  x1: number;
  y1: number;
}

interface LayoutTile extends Rect {
  value: number;
  children?: Entry[];
}

function padRect(rect: Rect, top: number, side: number): Rect {
  let x0 = rect.x0 + side;
  let y0 = rect.y0 + top;
  let x1 = rect.x1 - side;
  let y1 = rect.y1 - side;
  if (x1 < x0) {
    x0 = x1 = (x0 + x1) / 2;
  }
  if (y1 < y0) {
    y0 = y1 = (y0 + y1) / 2;
  }
  return { x0, y0, x1, y1 };
}

function isFixed(parent: Entry, child: Entry) {
  return parent.getType() === "result" && (child.getType() === "unknown"
    || child.getChildren().every(entry => entry.getType() === "section"));
}

function childBudgets(parent: Entry, children: Entry[], budget: number): number[] {
  let fixed = 0;
  let flexible = 0;
  for (const child of children) {
    if (isFixed(parent, child)) {
      fixed += Math.max(0, child.getSize());
    }
    else {
      flexible += Math.max(0, child.getSize());
    }
  }
  const scale = flexible > 0
    ? Math.min(1, Math.max(0, budget - fixed) / flexible)
    : 0;
  return children.map(child => Math.max(0, child.getSize()) * (isFixed(parent, child)
    ? 1
    : scale));
}

export function hashFromPath(path: Entry[]): string {
  return path.map((entry, index) => {
    const name = entry.getURLSafeName();
    let occurrence = 0;
    if (index > 0) {
      // Use report order, independent of layout size, filtering and sorting.
      for (const sibling of path[index - 1].getChildren()) {
        if (sibling === entry) {
          break;
        }
        if (sibling.getURLSafeName() === name) {
          occurrence++;
        }
      }
    }
    return occurrence
      ? `#${name}:${occurrence}`
      : `#${name}`;
  }).join("");
}

function findSegment(entries: Entry[], part: string): Entry | undefined {
  // A literal colon in a name is encoded, so only a raw suffix denotes a duplicate.
  const suffix = /:([1-9]\d*)$/.exec(part);
  const name = suffix
    ? part.slice(0, suffix.index)
    : part;
  let occurrence = suffix
    ? Number(suffix[1])
    : 0;
  let encoded: string;
  try {
    encoded = encodeURIComponent(decodeURIComponent(name));
  }
  catch {
    // Old links can contain literal percent signs.
    encoded = encodeURIComponent(name);
  }
  for (const entry of entries) {
    if (entry.getURLSafeName() === encoded && occurrence-- === 0) {
      return entry;
    }
  }
  // Legacy names can themselves end in :1 or contain literal escape sequences.
  const literal = encodeURIComponent(part);
  return literal !== encoded || suffix
    ? entries.find(entry => entry.getURLSafeName() === literal)
    : undefined;
}

export function pathFromHash(entry: Entry, hash: string): Entry[] | null {
  const parts = hash.replace(/^#/, "").split("#");
  if (!findSegment([entry], parts[0])) {
    return null;
  }
  const path = [entry];
  for (let i = 1; i < parts.length; i++) {
    const children = path[path.length - 1].getChildren();
    const found = findSegment(children, parts[i]);
    if (i < parts.length - 1 && (!found || found.getType() === "section")) {
      // Legacy section names such as .rodata#2 were written without escaping.
      const section = findSegment(children, parts.slice(i).join("#"));
      return section
        ? [...path, section]
        : null;
    }
    if (!found) {
      return null;
    }
    path.push(found);
  }
  return path;
}

export function buildViewportHierarchy(entry: Entry, width: number, height: number, selection: Entry[] | null = null) {
  let path = selection?.[0] === entry
    ? selection
    : [entry];
  // Compute the selected node's inherited physical-area budget by walking
  // its path, without building the rest of the hierarchy.
  let selectedBudget = Math.max(0, entry.getSize());
  for (let i = 1; i < path.length; i++) {
    const children: Entry[] = path[i - 1].getChildren();
    const index = children.indexOf(path[i]);
    if (index < 0) {
      path = [entry];
      selectedBudget = Math.max(0, entry.getSize());
      break;
    }
    selectedBudget = childBudgets(path[i - 1], children, selectedBudget)[index];
  }
  const expandedFile = path.find(item => item.getType() === "file");
  const omitted = new Map<number, number>();
  const tiles = new Map<Entry, LayoutTile>();
  const halfPad = PADDING / 2;
  let rect: Rect = {
    x0: 0,
    y0: 0,
    x1: Math.max(0, width),
    y1: Math.max(0, height),
  };
  const ancestorPadTop = Math.min(TOP_PADDING, rect.y1 / (path.length * 3));

  for (let i = 0; i < path.length - 1; i++) {
    // Each ancestor has one forced child and receives the padded bounds even
    // when there are no bytes to partition.
    tiles.set(path[i], {
      value: selectedBudget,
      ...rect,
      children: [path[i + 1]],
    });
    rect = padRect(padRect(rect, ancestorPadTop - halfPad, -halfPad), halfPad, halfPad);
  }

  function layoutSubtree(nodeEntry: Entry, value: number, bounds: Rect, expandChildren: boolean) {
    const tile: LayoutTile = { value, ...bounds };
    tiles.set(nodeEntry, tile);
    if (!expandChildren || (nodeEntry.getType() === "file" && nodeEntry !== expandedFile)) {
      return;
    }
    const children = nodeEntry.getChildren();
    if (children.length === 0) {
      return;
    }
    const budgets = childBudgets(nodeEntry, children, value);
    const candidates = children
      .map((child, index) => ({
        data: child,
        value: budgets[index],
        x0: 0,
        y0: 0,
        x1: 0,
        y1: 0,
      }))
      .sort((a, b) => a.data.getSize() - b.data.getSize());
    const inner = padRect(bounds, TOP_PADDING - halfPad, -halfPad);
    treemapSquarify(
      { value, children: candidates } as unknown as HierarchyRectangularNode<Entry>,
      inner.x0,
      inner.y0,
      inner.x1,
      inner.y1,
    );
    const visible = candidates.filter(child => (child.x1 - child.x0 - PADDING) >= MIN_TILE_SIDE
      && (child.y1 - child.y0 - PADDING) >= MIN_TILE_SIDE
      && (child.x1 - child.x0 - PADDING) * (child.y1 - child.y0 - PADDING) >= MIN_TILE_AREA);
    if (visible.length !== candidates.length) {
      omitted.set(nodeEntry.getID(), candidates.length - visible.length);
    }
    if (visible.length === 0) {
      return;
    }
    tile.children = visible.map(child => child.data);
    for (const child of visible) {
      const w = child.x1 - child.x0 - PADDING;
      const h = child.y1 - child.y0 - PADDING;
      layoutSubtree(
        child.data,
        child.value,
        padRect(child, halfPad, halfPad),
        w >= 12 && h >= TOP_PADDING + 12 && w * h >= MIN_EXPAND_AREA,
      );
    }
  }

  layoutSubtree(path[path.length - 1], selectedBudget, rect, true);

  const byID = new Map<number, ViewportNode>();
  const root = hierarchy(entry, item => tiles.get(item)?.children) as ViewportNode;
  root.eachBefore((node) => {
    const tile = tiles.get(node.data)!;
    node.value = tile.value;
    node.x0 = Math.round(tile.x0);
    node.y0 = Math.round(tile.y0);
    node.x1 = Math.round(tile.x1);
    node.y1 = Math.round(tile.y1);
    byID.set(node.data.getID(), node);
  });
  return { root, byID, omitted };
}
