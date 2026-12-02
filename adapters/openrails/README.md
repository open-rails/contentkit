# Content-item entitlements

Each version is independently accessible and named by its own id. Create a product entitlement with `access.VersionKey(appID, versionID)`, `<app>:content:<version id>`, for that exact version. The same subscription tier or channel membership can satisfy several versions' configured rules, but holding one version's key never opens a sibling.

ContentKit asks OpenRails for the authoritative held keys. This adapter does not copy the product catalog, grant access or migrate purchases. A version's parent content only groups the independently granted versions; no key names it.

`Products(merchant)` is `access.Products` for `Deps.Products`: the editor's "Sold in" panel lists the products whose entitlements include a version's key and adds the key to a product or takes it out. Each edit reads the product live and updates its entitlements conditionally on its revision, retrying when another edit lands between; it changes nothing else. The client's credential needs catalog write.
