// @openrails/contentkit-ui/admin: admin managers, editors, moderation,
// upload queues, location rules, crop/sortable/folder editors and shell
// primitives. Keeps heavy admin dependencies isolated from public browse pages.

export { ContentAdmin, type ContentAdminProps, type ContentAdminSection } from "./components/admin/content-admin.js";
export { AdminQuickSearch, type AdminQuickSearchProps } from "./components/admin/quick-search.js";
export { UserCommentStanding, useUserCommentStandingAccess, type UserCommentStandingProps } from "./components/admin/user-comment-standing.js";
export { LocationRuleManager, useLocationRuleManagerAccess, type LocationRuleManagerProps } from "./components/admin/location-rules.js";
export { contentStatus, type ContentStatus } from "./client/content-status.js";
export {
  ContentEditor,
  ContentManager,
  useContentManagerAccess,
  type BodyEditorProps,
  type ContentEditorProps,
  type ContentManagerProps,
} from "./components/admin/content-manager.js";
export { EntityManager, useEntityManagerAccess, type EntityManagerProps } from "./components/admin/entity-manager.js";
export { MediaItemPanel, VideoMediaEditor, videoPaths, type MediaItemPanelProps, type VideoMediaEditorProps } from "./components/admin/media-item-panel.js";
export { ReaderManifestEditor, type ReaderManifestEditorProps } from "./components/admin/reader-manifest.js";
export { PageNotices, type PageNoticesProps } from "./components/admin/page-notices.js";
export { UploadQueue, type UploadQueueProps } from "./components/admin/upload-queue.js";
export { ContentUpload, type ContentUploadProps } from "./components/admin/content-upload.js";
export type { BulkDraftDefaults } from "./components/admin/bulk-drafts.js";
export { NoAccess, Pager, useConfirm, type AdminFlowProps, type AdminRouteProps, type ConfirmOptions, type ContentKitGuard } from "./components/admin/shell.js";
export type { AdminNavigation, ContentKitAuth, StaffAccess, StaffArea } from "./react/admin.js";
export { CommentModeration, useCommentModerationAccess, type CommentModerationProps, type ModerationSection } from "./components/social/moderation.js";
export { BannedWords, IPBans, type ModerationRulesProps } from "./components/social/rules.js";
export { BanNotice, CommentBanDialog, CommentBans, type CommentBanDialogProps, type CommentBansProps } from "./components/social/bans.js";
export { MediaProcessingPanel, type MediaProcessingPanelProps } from "./components/media-processing-panel.js";
export { MediaFolderEditor, describeRules, type MediaFolderEditorHandle, type MediaFolderEditorProps } from "./components/media-folder-editor.js";
export { MediaReadinessNotice, type MediaReadinessNoticeProps } from "./components/media-readiness-notice.js";
export { EncodeProgress, encodeLabel, formatRemaining, type EncodeProgressProps } from "./components/encode-progress.js";
export { ImageCropDialog, type ImageCropDialogProps } from "./components/image-crop-dialog.js";
export { SortableList, type SortableListProps } from "./components/sortable-list.js";
export {
  SlotEditError,
  SlotEditMenu,
  SlotEditor,
  useSlotEditor,
  type SlotEditMenuProps,
  type SlotEditorProps,
  type SlotEditorState,
} from "./components/slot-editor.js";
export { AvatarUpload, CoverUpload, type SlotUploadProps } from "./components/slot-upload.js";
export {
  AccessEditor,
  ContentDetailsEditor,
  ContentSections,
  SegmentsEditor,
  VersionCover,
  VersionEditor,
  VersionsEditor,
  versionLabel,
  type VersionEditorProps,
} from "./components/content/editors.js";
export { EntityEditor, EntityMergeDialog, type EntityEditorProps, type EntityMergeDialogProps } from "./components/entities/editor.js";
export { EntityMembers, type EntityMembersProps } from "./components/entities/entity-members.js";
export { MembershipEditor, type MembershipEditorProps, type VersionChoice } from "./components/entities/memberships.js";
export { EntityImageEditor, type EntityImageEditorProps } from "./components/entities/banner.js";
export { EntityPicker, type EntityPickerProps } from "./components/entities/parts.js";
export { ChannelImageEditor, type ChannelImageEditorProps } from "./components/channels/banner.js";
export { ChannelPicker } from "./components/channels/directory.js";
