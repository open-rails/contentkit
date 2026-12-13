import { cn } from "cn";
import { useCallback, useState, type ReactNode } from "react";
import { toContentKitError, type ContentKitError } from "../../client/errors.js";
import { useMessages } from "../../i18n/context.js";
import { useErrorReporter, useGuarded, type ContentKitErrorHandler, type SocialOperation } from "../../react/context.js";
import { contentError, formatDate, relativeTime } from "./format.js";

/** Runs one async action at a time (through the flow's guard): its pending state and last error, reported once. */
export function useAction(operation: SocialOperation, onError?: ContentKitErrorHandler) {
  const report = useErrorReporter(onError);
  const guarded = useGuarded();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<ContentKitError | null>(null);
  const run = useCallback(
    async <T,>(fn: () => Promise<T>): Promise<T | undefined> => {
      setPending(true);
      setError(null);
      try {
        return await guarded(fn);
      } catch (e) {
        const err = toContentKitError(e);
        if (err.code !== "aborted") {
          setError(err);
          report(err, operation);
        }
        return undefined;
      } finally {
        setPending(false);
      }
    },
    [operation, report, guarded],
  );
  return { run, pending, error, setError };
}

/** A relative time with the full date as its title; nothing when the time is
 * unknown (an import that did not know it). */
export function RelativeTime({ at, className }: { at?: string; className?: string }) {
  const m = useMessages();
  if (!at) return null;
  return (
    <time dateTime={at} title={formatDate(m, at)} className={className}>
      {relativeTime(m, at)}
    </time>
  );
}

/** A failure line, announced politely. */
export function ErrorLine({ error, children, className }: { error?: ContentKitError | null; children?: ReactNode; className?: string }) {
  const m = useMessages();
  if (!error && !children) return null;
  return (
    <p role="alert" className={cn("text-sm text-destructive", className)}>
      {children ?? contentError(m, error)}
    </p>
  );
}
