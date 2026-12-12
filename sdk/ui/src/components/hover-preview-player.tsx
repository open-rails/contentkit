import { useEffect } from "react";
import { useHlsPlayer, type HlsPlayerOptions } from "../react/hls-player.js";

export interface HoverPreviewPlayerProps extends Pick<HlsPlayerOptions, "loader" | "refresh" | "expires" | "abr"> {
  video: HTMLVideoElement;
  src: string;
  at: number;
  onPlayingChange: (playing: boolean) => void;
}

/** Drives a muted HLS preview on an existing `<video>` once an inline preview activates. */
export function HoverPreviewPlayer({ video, src, loader, refresh, expires, abr, at, onPlayingChange }: HoverPreviewPlayerProps) {
  const player = useHlsPlayer({ src, loader, refresh, expires, abr, qualityKey: null });
  const { ref: attach, preview, unload, previewing, status } = player;
  useEffect(() => {
    attach(video);
    return () => attach(null);
  }, [attach, video]);
  useEffect(() => {
    preview(at);
    return () => unload();
  }, [preview, unload, at]);
  const playing = previewing && status === "playing";
  useEffect(() => {
    onPlayingChange(playing);
    return () => onPlayingChange(false);
  }, [playing, onPlayingChange]);
  return null;
}
