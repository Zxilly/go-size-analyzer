import { act, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { flushLog, resetCallback, setCallback } from "../runtime/fs";
import { MAX_LOG_LENGTH } from "../runtime/logLimit";
import { useBoundedLog } from "./useBoundedLog";

const marker = "[Earlier log output truncated]\n";

afterEach(() => {
  resetCallback();
  vi.useRealTimers();
});

it("batches a worker burst into one render and bounds pending and displayed text", () => {
  vi.useFakeTimers();
  let renders = 0;
  const { result, unmount } = renderHook(() => {
    renders++;
    return useBoundedLog();
  });
  act(() => {
    for (let index = 0; index < 10000; index++) {
      result.current.appendLog("x".repeat(1000));
    }
    result.current.appendLog("Error: invalid binary");
  });
  expect(renders).toBe(1);
  expect(vi.getTimerCount()).toBe(1);
  act(() => vi.advanceTimersByTime(50));
  expect(renders).toBe(2);
  expect(result.current.log.length).toBe(MAX_LOG_LENGTH);
  expect(result.current.log).toMatch(/Error: invalid binary$/);
  act(() => result.current.appendLog("later"));
  unmount();
  expect(vi.getTimerCount()).toBe(0);
});

it("preserves raw worker output across long lines and progress batches", () => {
  vi.useFakeTimers();
  const { result } = renderHook(useBoundedLog);
  setCallback(result.current.appendLog);
  const line = `${"a".repeat(16 * 1024 - 1)}😀${"b".repeat(16 * 1024)}`;
  globalThis.fs.writeSync(2, new TextEncoder().encode(line));
  act(() => vi.advanceTimersByTime(50));
  expect(result.current.log).toBe("a".repeat(16 * 1024 - 1));
  globalThis.fs.writeSync(2, new TextEncoder().encode("\nend\n"));
  flushLog();
  act(() => vi.advanceTimersByTime(50));
  expect(result.current.log).toBe(`${line}\nend\n`);
});

it.each([true, false])("preserves the marked worker tail when progress was rendered = %s", (renderProgress) => {
  vi.useFakeTimers();
  const { result } = renderHook(useBoundedLog);
  setCallback(result.current.appendLog);
  const encoder = new TextEncoder();
  globalThis.fs.writeSync(2, encoder.encode("old".repeat(6000)));
  if (renderProgress) {
    act(() => vi.advanceTimersByTime(50));
  }
  globalThis.fs.writeSync(2, encoder.encode(`${"x".repeat(MAX_LOG_LENGTH * 2)}end\n`));
  flushLog();
  act(() => vi.advanceTimersByTime(50));
  expect(result.current.log.length).toBeLessThanOrEqual(MAX_LOG_LENGTH);
  expect(result.current.log).toBe(`${marker + "x".repeat(MAX_LOG_LENGTH - marker.length - 4)}end\n`);
});

it.each([true, false])("protects the marker and surrogate pairs when trimming across batches = %s", (renderFirst) => {
  vi.useFakeTimers();
  const { result } = renderHook(useBoundedLog);
  const tail = "z".repeat(MAX_LOG_LENGTH - marker.length - 1);
  result.current.appendLog(`${marker}😀`);
  if (renderFirst) {
    act(() => vi.advanceTimersByTime(50));
  }
  result.current.appendLog(tail);
  act(() => vi.advanceTimersByTime(50));
  expect(result.current.log).toBe(marker + tail);
});
