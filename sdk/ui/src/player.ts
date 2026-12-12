// @openrails/contentkit-ui/player: HLS video player, mini player, poster,
// poster picker, hover preview and player utilities (isolating hls.js).

export {
  SpriteFrame,
  VideoPlayer,
  qualityLabel,
  type PlayerEvent,
  type PlayerHandoff,
  type PlayerMenuItem,
  type PlayerSlotContext,
  type VideoPlayerProps,
} from "./components/video-player.js";
export { VideoMiniPlayer, type VideoMiniPlayerProps } from "./components/video-mini-player.js";
export { VideoPoster, type VideoPosterProps } from "./components/video-poster.js";
export { VideoPosterPicker, formatTime, type VideoPickerProps, type VideoPosterPickerProps } from "./components/video-poster-picker.js";
export type { PlayerEndItem, PlayerEndScreen } from "./components/player-end-screen.js";
export { playerButtonClass } from "./components/player-controls.js";
export { HoverPreview, type HoverPreviewProps } from "./components/hover-preview.js";
export { EncodeProgress, encodeLabel, formatRemaining, type EncodeProgressProps } from "./components/encode-progress.js";
