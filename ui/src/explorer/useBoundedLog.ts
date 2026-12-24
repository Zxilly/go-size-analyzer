import { useCallback, useEffect, useRef, useState } from "react";
import { logTail, MAX_LOG_LENGTH, TRUNCATION_MARKER } from "../runtime/logLimit";

function appendChunk(previous: string, chunk: string): string {
  // A marked tail supersedes all earlier progress, even across render batches.
  const text = chunk.startsWith(TRUNCATION_MARKER)
    ? chunk
    : previous + chunk;
  return text.length > MAX_LOG_LENGTH
    ? TRUNCATION_MARKER + logTail(text, MAX_LOG_LENGTH - TRUNCATION_MARKER.length)
    : text;
}

/** Bound pending work as well as rendered logs, even if a worker sends a burst. */
export function useBoundedLog() {
  const [log, setLog] = useState("");
  const pendingRef = useRef("");
  const timerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const appendLog = useCallback((chunk: string) => {
    pendingRef.current = appendChunk(pendingRef.current, chunk);
    if (timerRef.current === undefined) {
      timerRef.current = setTimeout(() => {
        const batch = pendingRef.current;
        pendingRef.current = "";
        timerRef.current = undefined;
        setLog(previous => appendChunk(previous, batch));
      }, 50);
    }
  }, []);

  useEffect(() => () => {
    clearTimeout(timerRef.current);
    timerRef.current = undefined;
    pendingRef.current = "";
  }, []);
  return { log, appendLog };
}
