import { afterEach, describe, expect, it, vi } from "vitest";
import { flushLog, resetCallback, resetLog, setCallback } from "./fs";
import { MAX_LOG_LENGTH } from "./logLimit";

const marker = "[Earlier log output truncated]\n";
const limit = MAX_LOG_LENGTH - marker.length;
const progressSize = 16 * 1024;
const encoder = new TextEncoder();

function captureLog() {
  const chunks: string[] = [];
  setCallback(chunk => chunks.push(chunk));
  return chunks;
}

function write(text: string) {
  globalThis.fs.writeSync(2, encoder.encode(text));
}

afterEach(resetCallback);

describe("WASM stdout bridge", () => {
  it("bounds a diagnostic burst, emits at most five messages, and preserves the final error", () => {
    const callback = vi.fn();
    setCallback(callback);
    const bytes = new TextEncoder().encode("malformed DWARF entry\n".repeat(100));
    for (let index = 0; index < 1000; index++) {
      expect(globalThis.fs.writeSync(2, bytes)).toBe(bytes.length);
    }
    globalThis.fs.writeSync(2, new TextEncoder().encode("Error: invalid binary\n"));
    expect(callback).toHaveBeenCalledTimes(4);
    flushLog();
    expect(callback).toHaveBeenCalledTimes(5);
    const log: string = callback.mock.calls[callback.mock.calls.length - 1][0];
    expect(log.length).toBeLessThanOrEqual(MAX_LOG_LENGTH);
    expect(log).toContain("[Earlier log output truncated]");
    expect(log).toMatch(/Error: invalid binary\n$/);
    flushLog();
    expect(callback).toHaveBeenCalledTimes(5);
    resetLog();
    globalThis.fs.writeSync(2, new TextEncoder().encode("new analysis\n"));
    flushLog();
    expect(callback).toHaveBeenLastCalledWith("new analysis\n");
  });

  it("marks the entire retained tail of one enormous write before any progress", () => {
    const chunks = captureLog();
    write("x".repeat(MAX_LOG_LENGTH * 100));
    expect(chunks).toEqual([]);
    flushLog();
    expect(chunks).toEqual([marker + "x".repeat(limit)]);
    write("next");
    flushLog();
    expect(chunks[1]).toBe("next");
  });

  it("keeps progress before a burst separate from the marked tail", () => {
    const chunks = captureLog();
    const progress = "a".repeat(progressSize);
    write(progress + "discard me");
    write("b".repeat(limit + 1));
    write("end\n");
    expect(chunks).toEqual([progress]);
    flushLog();
    expect(chunks).toEqual([progress, marker + "b".repeat(limit - 4) + "end\n"]);
  });

  it.each(["汉", "😀"])("skips a partial %s at a giant write's byte boundary", (char) => {
    const chunks = captureLog();
    const tail = "x".repeat(limit - 1 - encoder.encode(char).length) + char;
    // Only the last continuation byte of the first character fits.
    write("discarded" + char + tail);
    flushLog();
    expect(chunks).toEqual([marker + tail]);
    expect(chunks.join("")).not.toContain("\uFFFD");
  });

  it("streams UTF-8 across writes, flushes incomplete bytes and resets decoder state", () => {
    const chunks = captureLog();
    const text = "汉字😀\n";
    for (const byte of encoder.encode(text)) {
      globalThis.fs.writeSync(2, Uint8Array.of(byte));
    }
    flushLog();
    expect(chunks).toEqual([text]);
    const partial = encoder.encode("😀").subarray(0, 2);
    globalThis.fs.writeSync(2, partial);
    flushLog();
    expect(chunks[1]).toBe("\uFFFD");
    globalThis.fs.writeSync(2, partial);
    resetLog();
    write(text);
    flushLog();
    expect(chunks[2]).toBe(text);
    globalThis.fs.writeSync(2, partial);
    write("汉".repeat(limit));
    flushLog();
    expect(chunks[3]).toBe(marker + "汉".repeat(Math.floor(limit / 3)));
  });

  it("prefers whole lines and never splits an emoji at the progress boundary", () => {
    const chunks = captureLog();
    const lines = "first\nsecond\n";
    const prefix = "a".repeat(progressSize - 1);
    write(lines + prefix);
    expect(chunks).toEqual([lines]);
    write("😀end");
    flushLog();
    expect(chunks).toEqual([lines, prefix, "😀end"]);
  });

  it("keeps the UTF-16 tail valid when repeated writes cut into an emoji", () => {
    const chunks = captureLog();
    for (let i = 0; i < 4; i++) {
      write("a".repeat(progressSize));
    }
    write("😀");
    write("b".repeat(limit - 1));
    flushLog();
    expect(chunks[4]).toBe(marker + "b".repeat(limit - 1));
  });
});
