import { base } from "./base/en.js";
import * as admin from "./admin/en.js";

/** Every English message: the defaults and the admin flows'. */
export const en = {
  ...base,
  ...admin.entitySave,
  ...admin.readerEditor,
  ...admin.contentAdmin,
  ...admin.admin,
  ...admin.standing,
  ...admin.editor,
  ...admin.pollManager,
  ...admin.contentManager,
  ...admin.mediaPanel,
  ...admin.uploadQueue,
  ...admin.moderationRules,
  ...admin.pageNotices,
  ...admin.pagePicker,
  ...admin.readerManifest,
  ...admin.stats,
  ...admin.locationRules,
  ...admin.soldIn,
};
