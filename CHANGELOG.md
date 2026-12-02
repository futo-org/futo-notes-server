# Changelog

## [v0.8.1](https://gitlab.futo.org/futo-notes/futo-notes-server/-/releases/v0.8.1)

[Compare to previous version](https://gitlab.futo.org/futo-notes/futo-notes-server/-/compare/v0.8.0...v0.8.1)

### Bug Fixes

- **ci**: version charts with releases and speed up tag pipelines ([8684258](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/868425833a1828f31933ef61b94a018adb1176bf))

## [v0.8.0](https://gitlab.futo.org/futo-notes/futo-notes-server/-/releases/v0.8.0)

[Compare to previous version](https://gitlab.futo.org/futo-notes/futo-notes-server/-/compare/v0.7.1...v0.8.0)

### Features

- **api**: add FUTO account pages, prompt=login sign-in and account sub for Clerk ([ad59e10](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/ad59e10f182ac7184c8ec48461c481a4670d29af))
- **mock-oidc**: mimic Clerk: no end_session endpoint, accept prompt=login ([73dee6a](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/73dee6a2e101dd28a98f8d5f504a78bed29dba0a))
- **billing**: refuse another billing country before charging, paying our page's subscriptions server-side with ConfirmationTokens ([1cb97b5](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/1cb97b5e6bf8a854dea35af2c672af16580e5223))
- **billing**: refuse self-checkout payments billed outside the chosen country ([83ff85d](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/83ff85dbf359183b9317beb6f739565d148ebe22))
- **billing**: accept Xcode StoreKit testing purchases in dev with APPLE_STOREKIT_XCODE ([d398a06](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/d398a06600ebdf4c8886ae4aec3b480bd0392596))
- **charts**: pass stripe.selfPaymentCountries to the API as STRIPE_SELF_PAYMENT_COUNTRIES ([af02d48](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/af02d484502d00434290d110138cdb6af6fd7d77))
- **dashboard**: ask for the billing country before web checkout ([6761656](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/676165608fdca34ea12d2bb39f62bad3e00da8e3))
- **billing**: route Stripe checkout by billing country, with Managed Payments outside STRIPE_SELF_PAYMENT_COUNTRIES ([fc0b556](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/fc0b556e7ff9dedf290c4f2289c82d238d2ae7bd))
- **billing**: replace Stripe embedded checkout with our own checkout page and Payment Element ([de12d7f](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/de12d7f0cfbbd44d1003cae61a83f5691971b0e5))
- **api**: answer sign-in callback errors with dashboard error pages ([0e85ea1](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/0e85ea13f26e8f0a1b00102b6aa29ff1a508813d))
- **dashboard**: restyle as the FUTO Notes app and fix device, status, deletion, header and region display ([11ad624](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/11ad62425f4a94000252b7e748666ef0e5be9d15))
- **hosted-stack**: pass HOSTED_STACK_ALLOWED_EMAIL_DOMAINS to the API ([703eccf](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/703eccf960ec0e58365518cc47b2670f05a7486d))
- **charts**: render ALLOWED_EMAIL_DOMAINS from allowedEmailDomains ([323fafc](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/323fafc9b51b2c3b1d3fd6901fe2d4256952d68f))
- **api**: limit new accounts to ALLOWED_EMAIL_DOMAINS ([8c2c137](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/8c2c137568eff233ade2a44122aac5e125b0e182))
- **config**: parse ALLOWED_EMAIL_DOMAINS ([fd6caef](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/fd6caef3dd447c3b7f74a778e64818162aee55ad))
- **mockoidc**: let a login mark its email unverified ([68cd914](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/68cd914fa0dc098030c76f13d58c5f2d2aa7f1db))
- **billing**: bind App Store purchases without appAccountToken by row or submitter ([7fafc2c](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/7fafc2c83519a73c381df13c624e2e3ba7156341))
- **charts**: render the Stripe settings when stripe.priceId is set ([e9d2dfe](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/e9d2dfebe85319bea714c0c47b13b873eb087d97))
- **dev**: link the embedded checkout demos from the billing panel ([73a450c](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/73a450c05e9e32bd9313b3e3c8a9e0ef95ae229c))
- **billing**: add the Stripe web provider with embedded checkout, matching accounts by OIDC sub ([c52e280](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/c52e28053e64b200c61e63bdac5d3c99e4927d4e))
- **events**: end a session's or user's sync streams on request ([df84d86](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/df84d86c632ee34ce641929e7022b3b232b69a66))
- **hosted-stack**: let HOSTED_STACK_PROJECT run several stacks side by side ([2a68766](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/2a6876676ea894e3f3e0e2562b383c57edbcde97))
- **hosted**: say when a pending deletion purges in its 403 ([6d39fdb](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/6d39fdbe64b22f14913b2fb203aab4b0e718e500))
- **hosted**: register the App Store and Play billing providers when configured ([378246b](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/378246b3cda5c35d9d72e6122b7c983298ef2bf9))
- **charts**: pass the App Store and Play billing settings to the API ([297897f](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/297897f2ce1c5501f5e596eb42bb5827409cda44))
- **config**: read the APPLE_* and PLAY_* store billing settings ([9dd774d](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/9dd774dc8af30e384c93bcde12cd8079f16ce3b1))
- **billing**: add the Google Play provider with subscriptionsv2 and verified RTDN pushes ([4a0ddd7](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/4a0ddd7d418c2e04227e5f3a00fc0b2982fa8425))
- **billing**: add the App Store provider with JWS chain verification and the Server API ([faf168e](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/faf168e882ded7e5ba460958c27429c0b0037118))
- **hosted-stack**: run the test stack and api:dev with the mock web payment provider ([5443d5d](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/5443d5d9ee7a4752edbf5a4f23a84cc04d48b0b7))
- **dev**: add a billing panel to /dev ([897e063](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/897e0631617f59faff86087d6f61c190a3394dac))
- **charts**: pass the Resend URL, From address and API key to the API ([1ee7474](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/1ee7474c7bca909a60773a1b1a30bedc27e8c5ab))
- **hosted**: gate writes on a subscription, serve billing endpoints and webhooks, mock web provider, lapse and purge jobs ([3139235](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/313923534024bc227347270e71ca520f60b0fd5f))
- **dev**: run Mailpit and mock-resend in the hosted dev stack and point api:dev at them ([1a57afb](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/1a57afba02721a1f614c05dc19e4ab00c73d94a3))
- **mail**: send an Idempotency-Key per user, template and lapse ([a7b3a1d](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/a7b3a1d6af2a90bbc4b7eeb3fd16717491cfe353))
- **hosted**: send the lapse emails to the signed-in user from /dev ([0d3f34f](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/0d3f34f099a395fd809e5ab28d144f6b771a354d))
- **storage**: mint read-only access tokens and refuse uploads without the write scope ([dffad6b](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/dffad6ba7fac0a740951b393a9cfe38d1adbf872))
- **hosted**: stamp each lapse email after it sends so a retried job never sends twice ([5a64837](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/5a648371cf61f8f84d634ae8896a7e85035e4f9d))
- **billing**: store entitlements, bind store subscriptions, and compute entitlement on authentication ([b51620a](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/b51620aa806dbe2fde667d7cef7439631e2e3a0f))
- **hosted**: add a mail sender with a Resend driver and the lapse email templates ([e04ebc2](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/e04ebc20ab65d9def9ddc0c5b5a91775932895b1))
- **hosted**: define the billing provider interface and subscription events ([bc55d6e](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/bc55d6e9828b9d87f711918c77754cfb2cee9471))

### Bug Fixes

- **ci**: give the buildx context a name no builder uses ([43e40cf](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/43e40cf5ca1e398dac53790bc42c36cceb63d8e9))
- **scripts**: sqlite-migration-rehearsal really runs its Rust cases ([65d3d12](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/65d3d12171ccc4cfff31b34c84bb7df621f04664))
- **deps**: update module go.opentelemetry.io/otel/sdk to v1.47.0 [security] ([d6c5772](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/d6c57727504d875ec142759c90b50730abd4d4e0))
- **deps**: update module go.opentelemetry.io/otel to v1.47.0 [security] ([06e65b5](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/06e65b552527373d212cd39725ad7d715489662c))
- **deps**: update module github.com/go-chi/chi/v5 to v5.4.0 [security] ([a5988c4](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/a5988c42caca620c160dd65103bde5680f58033c))
- **billing**: refuse a second payment while another tab's 3-D Secure payment is pending ([31ae94c](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/31ae94c0ab4e325fe626e33cb7f9bdac81e51e6d))
- **dashboard**: say the country step's Managed Payments sale is through Link, as Stripe's page does ([dd9b177](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/dd9b17768b0fda7a83defb85e54a25bb0a860482))
- **hosted-stack**: find the stack's containers under HOSTED_STACK_PROJECT ([c521225](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/c521225b8b8d9cac83725463dd75b34681c374be))
- **hosted**: end a sync stream when its session ends or its account goes pending deletion ([1dc08b9](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/1dc08b9e57867805452df18997642178fe142708))
- **mock-oidc**: record a fresh sign-in on /test/authorize ([e118585](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/e118585f5e76da7affd1fc69d7f4d2b4a9a669cf))
- **hosted**: send purge_at in UTC and name the batch upload route in the spec ([ac5d32c](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/ac5d32c283aa8687f7a81dc83bddd4ae766cd0b3))
- **hosted-stack**: default the API to port 3125 and build host-only for local smoke runs ([7553491](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/755349146ffdb417c8d5ddca15cddd2a8f33733e))
- **billing**: acknowledge pending Play purchases from notifications, not only on submit ([cdc3e08](https://gitlab.futo.org/futo-notes/futo-notes-server/-/commit/cdc3e087576a8f336ffb6cc50fc5b0fa2efe2e5e))
