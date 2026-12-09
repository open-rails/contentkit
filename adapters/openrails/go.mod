module github.com/open-rails/contentkit/adapters/openrails

go 1.27.4

require (
	github.com/open-rails/contentkit v0.151.0
	github.com/open-rails/openrails v0.292.0
)

require (
	github.com/goccy/go-yaml v1.19.2 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/maypok86/otter/v2 v2.3.1-0.20261012174237-6b4979235160 // indirect
	github.com/open-rails/authkit v1.67.0 // indirect
	github.com/open-rails/helpers v1.28.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
)

// Tests use the checkout's entitlement-reader contract.
replace github.com/open-rails/contentkit => ../..
