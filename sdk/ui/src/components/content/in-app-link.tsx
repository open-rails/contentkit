import { useContext, type ComponentProps, type MouseEvent } from "react";
import { isSameOriginUrl, safeUrl } from "../../client/safe-url.js";
import { ContentKitContext } from "../../react/context.js";

/** Whether a primary click on an anchor should be handled by the host SPA router rather than the browser. */
export function isClientNavigation(e: MouseEvent<HTMLAnchorElement>, url: string | undefined): url is string {
  return (
    !!url &&
    !e.currentTarget.target &&
    !e.currentTarget.hasAttribute("download") &&
    isSameOriginUrl(url) &&
    !e.defaultPrevented &&
    e.button === 0 &&
    !e.metaKey &&
    !e.ctrlKey &&
    !e.shiftKey &&
    !e.altKey
  );
}

/** A plain link followed in-app through the provider's navigate, when the host gives one. */
export function InAppLink({ href, onClick, ...props }: ComponentProps<"a"> & { href: string }) {
  const navigate = useContext(ContentKitContext)?.navigate;
  const safe = safeUrl(href);
  return (
    <a
      {...props}
      href={safe}
      onClick={(e) => {
        onClick?.(e);
        if (!navigate || !isClientNavigation(e, safe)) return;
        e.preventDefault();
        navigate(safe);
      }}
    />
  );
}
