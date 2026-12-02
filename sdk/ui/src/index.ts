// @openrails/contentkit-ui: styled ContentKit components, ContentKitUiProvider
// and i18n. Components that talk to ContentKit need ContentKitProvider from
// `./react`. Their isolated stylesheet is `./styles.css`, which hosts import.
import "./styles.css";

export { ContentKitUiProvider, type ContentKitUiProviderProps } from "./provider.js";
export { ContentKitUiRoot } from "./scope.js";
export type { ContentKitUiAppearance, ContentKitUiDensity, ContentKitUiTheme, ContentKitUiVariables } from "./appearance.js";
export { EncodeProgress, encodeLabel, formatRemaining, type EncodeProgressProps } from "./components/encode-progress.js";
export { ImageCropDialog, type ImageCropDialogProps } from "./components/image-crop-dialog.js";
export { SlotImage, type SlotImageProps } from "./components/slot-image.js";
export { DensityContext, RenditionImg, useRendition, type RenditionImgProps, type UseRenditionOptions } from "./components/rendition-img.js";
export {
  SlotEditError,
  SlotEditMenu,
  SlotEditor,
  useSlotEditor,
  type SlotEditMenuProps,
  type SlotEditorProps,
  type SlotEditorState,
} from "./components/slot-editor.js";
export { VideoPoster, type VideoPosterProps } from "./components/video-poster.js";
export { VideoPosterPicker, formatTime, type VideoPickerProps, type VideoPosterPickerProps } from "./components/video-poster-picker.js";
export { MediaGallery, type MediaGalleryProps } from "./components/media-gallery.js";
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
export type { PlayerEndItem, PlayerEndScreen } from "./components/player-end-screen.js";
export { playerButtonClass } from "./components/player-controls.js";
export { AvatarUpload, CoverUpload, type SlotUploadProps } from "./components/slot-upload.js";
export { MediaFolderEditor, describeRules, type MediaFolderEditorHandle, type MediaFolderEditorProps } from "./components/media-folder-editor.js";
export { SortableList, type SortableListProps } from "./components/sortable-list.js";
export { HoverPreview, type HoverPreviewProps } from "./components/hover-preview.js";
export { LazyMount, type LazyMountProps } from "./components/lazy-mount.js";
export { MediaReadinessNotice, type MediaReadinessNoticeProps } from "./components/media-readiness-notice.js";
export * from "./components/social/index.js";
export * from "./components/entities/index.js";
export * from "./components/channels/index.js";
export * from "./components/content/index.js";
export { ContentAdmin, type ContentAdminProps, type ContentAdminSection } from "./components/admin/content-admin.js";
export { AdminQuickSearch, type AdminQuickSearchProps } from "./components/admin/quick-search.js";
export { UserCommentStanding, useUserCommentStandingAccess, type UserCommentStandingProps } from "./components/admin/user-comment-standing.js";
export { PollManager, pollState, usePollManagerAccess, type PollManagerProps } from "./components/admin/poll-manager.js";
export { LocationRuleManager, useLocationRuleManagerAccess, type LocationRuleManagerProps } from "./components/admin/location-rules.js";
export { ContentEditor, ContentManager, contentStatus, useContentManagerAccess, type BodyEditorProps, type ContentEditorProps, type ContentManagerProps, type ContentStatus } from "./components/admin/content-manager.js";
export { EntityManager, useEntityManagerAccess, type EntityManagerProps } from "./components/admin/entity-manager.js";
export { MediaItemPanel, VideoMediaEditor, videoPaths, type MediaItemPanelProps, type VideoMediaEditorProps } from "./components/admin/media-item-panel.js";
export { StatsDashboard, type StatsDashboardProps, type ActivitySeries } from "./components/admin/stats-dashboard.js";
export { ReaderManifestEditor, type ReaderManifestEditorProps } from "./components/admin/reader-manifest.js";
export { PageNotices, type PageNoticesProps } from "./components/admin/page-notices.js";
export { ContentKeyPicker, EntitlementKey, SoldInPanel, keyText, priceText, type ContentKeyPickerProps, type EntitlementKeyProps, type SoldInPanelProps } from "./components/admin/sold-in.js";
export { UploadQueue, type UploadQueueProps } from "./components/admin/upload-queue.js";
export { NoAccess, Pager, useConfirm, type AdminFlowProps, type AdminRouteProps, type ConfirmOptions, type ContentKitGuard } from "./components/admin/shell.js";
export type { AdminNavigation, ContentKitAuth, StaffAccess, StaffArea } from "./react/admin.js";
export {
  createTranslator,
  defaultMessages,
  defineMessages,
  resolveMessages,
  type MessageKey,
  type MessageVars,
  type Translator,
  type ContentKitUiMessageBundle,
  type ContentKitUiMessages,
  type ContentKitUiTranslate,
} from "./i18n/messages.js";
export { useMessages } from "./i18n/context.js";



export { ContentUpload, type ContentUploadProps } from "./components/admin/content-upload.js";
export type { BulkDraftDefaults } from "./components/admin/bulk-drafts.js";
export { MediaProcessingPanel, type MediaProcessingPanelProps } from "./components/media-processing-panel.js";
