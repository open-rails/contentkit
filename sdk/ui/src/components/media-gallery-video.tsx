import { cn } from "cn";
import { useCallback, useState } from "react";
import type { GalleryMediaItem } from "../client/gallery.js";
import type { PublicPreset } from "../client/public.js";
import type { HlsPlayerOptions } from "../react/hls-player.js";
import { useInlinePreview } from "../react/inline-preview.js";
import { HoverPreviewPlayer } from "./hover-preview-player.js";
import { SpriteFrame, VideoPlayer } from "./video-player.js";

export interface MediaGalleryVideoSlideProps extends Pick<HlsPlayerOptions, "loader" | "refresh" | "expires" | "abr"> {
  base: string | null;
  poster?: PublicPreset | string;
  start: number;
  width?: number;
  height?: number;
  duration?: number;
  active: boolean;
  lightbox?: boolean;
  inlinePreview?: boolean;
  label: string;
}

/** Lazy-loaded video slide for MediaGallery so image-only galleries do not pull VideoPlayer. */
export function MediaGalleryVideoSlide({
  base,
  poster,
  start,
  width,
  height,
  duration,
  active,
  lightbox,
  inlinePreview,
  loader,
  refresh,
  expires,
  abr,
  label,
}: MediaGalleryVideoSlideProps) {
  return (
    <VideoPlayer
      inlinePreview={lightbox ? false : inlinePreview}
      previewStart={start}
      layout="fill"
      base={base}
      poster={poster}
      width={width}
      height={height}
      duration={duration}
      active={active}
      loader={loader}
      refresh={refresh}
      expires={expires}
      abr={abr}
      label={label}
      className={lightbox ? "bg-transparent" : undefined}
    />
  );
}

export interface MediaGalleryVideoTilePreviewProps extends Pick<HlsPlayerOptions, "loader" | "refresh" | "expires" | "abr"> {
  base: string;
  start: number;
  target: HTMLElement | null;
  inlinePreview?: boolean;
  showSprite: boolean;
}

/** Lazy-loaded sprite frame and inline HLS preview for MediaGallery video tiles. */
export function MediaGalleryVideoTilePreview({
  base,
  start,
  target,
  inlinePreview,
  loader,
  refresh,
  expires,
  abr,
  showSprite,
}: MediaGalleryVideoTilePreviewProps) {
  const [video, setVideo] = useState<HTMLVideoElement | null>(null);
  const [active, setActive] = useState(false);
  const [playing, setPlaying] = useState(false);
  const begin = useCallback(() => setActive(true), []);
  const end = useCallback(() => {
    setActive(false);
    setPlaying(false);
  }, []);
  useInlinePreview({ setting: inlinePreview, available: true, target, start: begin, stop: end });
  return (
    <>
      {showSprite && <SpriteFrame vtt={`${base}sprite.vtt`} loader={loader} fit="cover" />}
      <video
        ref={setVideo}
        muted
        playsInline
        preload="none"
        aria-hidden
        tabIndex={-1}
        className={cn(
          "pointer-events-none absolute inset-0 size-full object-cover opacity-0 transition-opacity duration-300 motion-reduce:transition-none",
          playing && "opacity-100",
        )}
        data-ckui="tile-preview"
      />
      {active && video && (
        <HoverPreviewPlayer
          video={video}
          src={`${base}master.m3u8`}
          loader={loader}
          refresh={refresh}
          expires={expires}
          abr={abr}
          at={start}
          onPlayingChange={setPlaying}
        />
      )}
    </>
  );
}

export type { GalleryMediaItem };
