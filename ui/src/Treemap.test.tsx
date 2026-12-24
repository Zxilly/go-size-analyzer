import type { Package } from "./schema/schema.ts";
import { fireEvent, render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { getTestResult } from "./test/testhelper.ts";
import { ContainerImpl, createEntry, DisasmImpl, PackageImpl } from "./tool/entry.ts";
import TreeMap from "./TreeMap.tsx";

function getTestEntry() {
  return createEntry(getTestResult());
}

describe("treeMap", () => {
  it("render snapshot", () => {
    const rr = render(
      <TreeMap entry={getTestEntry()} />,
    );

    expect(rr.container).toMatchSnapshot();
  });

  it("render with hash", () => {
    window.location.hash = "#bin-linux-1.21-amd64#std-packages#runtime#runtime1.go";

    const { getByText } = render(
      <TreeMap entry={getTestEntry()} />,
    );

    const rect = getByText("runtime1.go");
    expect(rect).toBeInTheDocument();

    const strokeEle = rect.parentElement?.children.item(0);
    expect(strokeEle).not.toBeNull();

    // <rect fill="rgb(80, 149, 149)" rx="2" ry="2" width="1780" height="1002" stroke="#fff" stroke-width="2"></rect>
    expect(strokeEle).toHaveAttribute("stroke", "#fff");
    expect(strokeEle).toHaveAttribute("stroke-width", "2");
  });

  it("auto set hash", () => {
    const { getByText } = render(
      <TreeMap entry={getTestEntry()} />,
    );

    const rect = getByText("symtab.go");

    fireEvent.click(rect);

    expect(window.location.hash).toBe("#bin-linux-1.21-amd64#std-packages#runtime#symtab.go");
  });

  it("accept invalid hash", () => {
    window.location.hash = "#invalid-hash";

    const { getByText } = render(
      <TreeMap entry={getTestEntry()} />,
    );

    expect(getByText("Main Packages Size")).not.toBeNull();
    expect(getByText("Std Packages Size")).not.toBeNull();
  });

  it("should handle move event", async () => {
    const { getByText, container } = render(
      <TreeMap entry={getTestEntry()} />,
    );

    const svg = container.querySelector("svg");
    expect(svg).not.toBeNull();

    const rect = getByText("symtab.go");

    const user = userEvent.setup();

    await user.pointer({
      coords: {
        x: 1,
        y: 1,
      },
    });
    await user.hover(rect);

    const tooltip = document.querySelector(".tooltip");
    expect(tooltip).not.toBeNull();
  });
});

function labelMetrics(text: Element) {
  const scale = Number(text.getAttribute("transform")?.match(/scale\((.*)\)/)?.[1] ?? 1);
  const center = Number(text.getAttribute("y")) * scale;
  const height = Number(text.parentElement!.querySelector("rect")!.getAttribute("height"));
  return { scale, center, height };
}

it("centers labels on unexpanded files, empty containers and containers with only culled children", () => {
  const pkg = new PackageImpl({
    name: "pkg",
    size: 100,
    type: "main",
    subPackages: {},
    symbols: [],
    files: [
      {
        file_path: "source.go",
        functions: [
          { name: "Read", code_size: 100, addr: 1 },
        ],
      },
    ],
  });
  const view = render(<TreeMap entry={pkg} />);
  expect(view.queryByText("Read")).not.toBeInTheDocument();
  const file = labelMetrics(view.getByText("source.go"));
  expect(Math.abs(file.center - file.height / 2)).toBeLessThan(1);

  for (const children of [
    [],
    [
      new DisasmImpl("tiny", 1),
    ],
  ]) {
    const container = new ContainerImpl("Group", "group", 1_000_000, children);
    view.rerender(<TreeMap entry={container} />);
    expect(view.container.querySelectorAll(".node")).toHaveLength(1);
    const group = labelMetrics(view.getByText("Group"));
    expect(Math.abs(group.center - group.height / 2)).toBeLessThan(1);
  }
});

it.each([25, 60])("fits or hides compressed headers along a %i-level selection", (depth) => {
  let pkg: Package = {
    name: "leaf",
    type: "main",
    files: [],
    symbols: [],
    subPackages: {},
    size: 0,
  };
  for (let index = 1; index < depth; index++) {
    pkg = {
      ...pkg,
      name: `p${index}`,
      subPackages: { child: pkg },
    };
  }
  const entry = new PackageImpl(pkg);
  window.location.hash = Array.from({ length: depth }, (_, index) => index === depth - 1
    ? "#leaf"
    : `#p${depth - index - 1}`).join("");
  const view = render(<TreeMap entry={entry} />);
  const nodes = view.container.querySelectorAll(".node");
  expect(nodes).toHaveLength(depth);
  const top = (node: Element) => Number(node.getAttribute("transform")!.match(/,(\d+)\)/)![1]);
  for (let index = 0; index < depth - 1; index++) {
    const strip = top(nodes[index + 1]) - top(nodes[index]);
    const text = nodes[index].querySelector("text");
    if (depth === 60) {
      expect(text).toBeNull();
      continue;
    }
    expect(text).not.toBeNull();
    const { scale, center } = labelMetrics(text!);
    expect(center).toBeCloseTo(strip / 2, 1);
    expect(center - 6.4 * scale).toBeGreaterThanOrEqual(0);
    expect(center + 6.4 * scale).toBeLessThanOrEqual(strip);
  }
  expect(view.getByText("leaf")).toBeInTheDocument();
});
