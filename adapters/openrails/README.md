# Content-item entitlements

Each version is independently accessible and named by its own id. Create a product entitlement with `access.VersionKey(appID, versionID)`, `<app>:content:<version id>`, for that exact version. The same subscription tier or channel membership can satisfy several versions' configured rules, but holding one version's key never opens a sibling.

ContentKit asks OpenRails for the authoritative held keys. This adapter does not copy the product catalog, grant access or migrate purchases. A version's parent content only groups the independently granted versions; no key names it.
