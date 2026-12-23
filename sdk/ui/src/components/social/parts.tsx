import { cn } from "cn";
import { useEffect, useId, useState, type ReactNode } from "react";
import type { ContentKitClient } from "../../client/client.js";
import { safeUrl } from "../../client/safe-url.js";
import type { PublicUser } from "../../client/generated/wire.js";
import { useMessages } from "../../i18n/context.js";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "#ckui/ui/alert-dialog";
import { Avatar, AvatarFallback, AvatarImage } from "#ckui/ui/avatar";
import { Input } from "#ckui/ui/input";
import { Label } from "#ckui/ui/label";

export { contentError, formatDate, relativeTime } from "./format.js";
export { ErrorLine, RelativeTime, useAction } from "./feedback.js";

/** A user's avatar, or their initial. */
export function UserAvatar({ user, name, size = "default" }: { user?: PublicUser; name: string; size?: "default" | "sm" | "lg" }) {
  return (
    <Avatar size={size}>
      {!user?.deleted && user?.avatar && <AvatarImage src={user.avatar} srcSet={user.avatar_srcset} sizes={size === "lg" ? "40px" : size === "sm" ? "24px" : "32px"} alt="" loading="lazy" />}
      <AvatarFallback aria-hidden>{(name.trim()[0] ?? "?").toUpperCase()}</AvatarFallback>
    </Avatar>
  );
}

/** A user's name, linked when the host gives a profile URL. */
export function UserName({ user, name, href, className }: { user?: PublicUser; name: string; href?: (u: PublicUser) => string | undefined; className?: string }) {
  const { t } = useMessages();
  if (user?.deleted) name = t("comments.deletedAuthor");
  const url = user && !user.deleted ? safeUrl(href?.(user)) : undefined;
  const cls = cn("font-medium text-foreground", className);
  return url ? (
    <a href={url} className={cn(cls, "hover:underline")}>
      {name}
    </a>
  ) : (
    <span className={cls}>{name}</span>
  );
}

/** A confirmation for a destructive action; with typed, the word must be typed first (acts that cannot be undone). */
export function ConfirmDialog(p: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  description?: ReactNode;
  confirm: ReactNode;
  typed?: string;
  onConfirm: () => void;
}) {
  const { t } = useMessages();
  const id = useId();
  const [word, setWord] = useState("");
  useEffect(() => {
    if (p.open) setWord("");
  }, [p.open]);
  const ready = !p.typed || word.trim().toLowerCase() === p.typed.toLowerCase();
  return (
    <AlertDialog open={p.open} onOpenChange={p.onOpenChange}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{p.title}</AlertDialogTitle>
          {p.description && <AlertDialogDescription>{p.description}</AlertDialogDescription>}
        </AlertDialogHeader>
        {p.typed && (
          <div className="grid gap-1.5">
            <Label htmlFor={`${id}-typed`}>{t("common.typeToConfirm", { word: p.typed })}</Label>
            <Input id={`${id}-typed`} value={word} autoComplete="off" onChange={(e) => setWord(e.target.value)} />
          </div>
        )}
        <AlertDialogFooter>
          <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
          <AlertDialogAction
            variant="destructive"
            disabled={!ready}
            onClick={() => {
              if (!ready) return;
              p.onConfirm();
              p.onOpenChange(false);
            }}
          >
            {p.confirm}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}

/**
 * Titles of the contents comments are on, from one staff lookup per set of
 * ids; a content the caller can't manage keeps its raw reference.
 */
export function useContentTitles(client: ContentKitClient | undefined, ids: readonly string[]): Record<string, string> {
  const key = [...new Set(ids)].sort().slice(0, 100).join(",");
  const [titles, setTitles] = useState<Record<string, string>>({});
  useEffect(() => {
    if (!client || !key) return;
    const controller = new AbortController();
    const wanted = key.split(",");
    client.contents.manage({ ids: wanted, limit: wanted.length }, controller.signal).then(
      (items) => setTitles((cur) => ({ ...cur, ...Object.fromEntries(items.map((c) => [c.id, c.title])) })),
      () => {},
    );
    return () => controller.abort();
  }, [client, key]);
  return titles;
}

/** Where a comment is: the content's title when known, else its kind and id. */
export function ContentTarget({ kind, id, title, href }: { kind: string; id: string; title?: string; href?: string }) {
  const label = title || `${kind}/${id}`;
  const url = safeUrl(href);
  return url ? (
    <a className="hover:underline" href={url}>
      {label}
    </a>
  ) : (
    <>{label}</>
  );
}
