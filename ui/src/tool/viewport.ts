import type { HierarchyNode, HierarchyRectangularNode } from "d3-hierarchy";
import type { Entry } from "./entry.ts";
import { hierarchy, treemap, treemapSquarify } from "d3-hierarchy";
import { PADDING, TOP_PADDING } from "./const.ts";

// Tiny rectangles remain part of their parent's area. Zooming recalculates
// the partition; the selected parent's item browser also exposes every child.
export const MIN_TILE_AREA = 256;
const MIN_TILE_SIDE = 4;
const MIN_EXPAND_AREA = 1024;

type ViewNode = HierarchyRectangularNode<Entry> & { value: number; depth: number; height: number };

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
  let createdNodes = 0;

  function makeNode(data: Entry, value: number, parent: ViewNode | null): ViewNode {
    // Only immediate children enter D3. Subtrees are opened after their
    // rectangle is known, so offscreen detail never becomes a hierarchy.
    const node = hierarchy(data, () => null) as ViewNode;
    node.value = value;
    node.parent = parent;
    node.depth = parent
      ? parent.depth + 1
      : 0;
    createdNodes++;
    return node;
  }

  function expand(node: ViewNode) {
    if (node.data.getType() === "file" && node.data !== expandedFile) {
      return;
    }
    const children = node.data.getChildren();
    if (children.length === 0) {
      return;
    }
    const budgets = childBudgets(node.data, children, node.value);
    node.children = children.map((child, index) => makeNode(child, budgets[index], node))
      .sort((a, b) => a.data.getSize() - b.data.getSize());
  }

  const root = makeNode(entry, selectedBudget, null);
  let cursor = root;
  for (const item of path.slice(1)) {
    const child = makeNode(item, selectedBudget, cursor);
    cursor.children = [child];
    cursor = child;
  }
  expand(cursor);

  const layout = treemap<Entry>()
    .size([
      Math.max(0, width),
      Math.max(0, height),
    ])
    .paddingInner(PADDING)
    .paddingTop(node => node.depth < path.length - 1
      ? Math.min(TOP_PADDING, Math.max(0, height) / (path.length * 3))
      : TOP_PADDING)
    .round(true)
    .tile((node, x0, y0, x1, y1) => {
      // Each ancestor has just one forced child. D3 supplies the padded
      // bounds even when there are no bytes to partition.
      if (node.depth < path.length - 1) {
        Object.assign(node.children![0], { x0, y0, x1, y1 });
        return;
      }
      treemapSquarify(node, x0, y0, x1, y1);
      const children = node.children ?? [];
      const visible = children.filter(child => (child.x1 - child.x0 - PADDING) >= MIN_TILE_SIDE
        && (child.y1 - child.y0 - PADDING) >= MIN_TILE_SIDE
        && (child.x1 - child.x0 - PADDING) * (child.y1 - child.y0 - PADDING) >= MIN_TILE_AREA);
      if (visible.length !== children.length) {
        omitted.set(node.data.getID(), children.length - visible.length);
      }
      node.children = visible.length ? visible : undefined;
      for (const child of visible) {
        const w = child.x1 - child.x0 - PADDING;
        const h = child.y1 - child.y0 - PADDING;
        if (w >= 12 && h >= TOP_PADDING + 12 && w * h >= MIN_EXPAND_AREA) {
          expand(child as ViewNode);
        }
      }
    });
  // D3 visits children after each tile callback, including the new shallow
  // children attached above. Values are never recomputed from visible leaves.
  layout(root);
  const byID = new Map<number, HierarchyNode<Entry>>();
  root.eachAfter((node) => {
    (node as ViewNode).height = node.children
      ? 1 + node.children.reduce((height, child) => Math.max(height, child.height), 0)
      : 0;
    byID.set(node.data.getID(), node);
  });
  return { root, byID, omitted, createdNodes };
}
