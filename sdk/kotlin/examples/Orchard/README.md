# Orchard browser sign-in

By default the example opens an exported Wendy login. To enable interactive
sign-in, register the app’s OAuth client with the HTTPS redirect
`https://<callbackHost>/auth/callback`. Associate that host with your Android
application ID and signing certificate using Digital Asset Links. The browser
must be able to verify the association. AndroidX Auth Tab opens the system
browser. Browsers falling back to Custom Tabs return through the same App Link.

Set these Gradle project properties in the consuming project or pass them with
`-P`. Replace the illustrative values with the trusted deployment’s settings.
These values ship in the application. Never include credentials.

```properties
orchard.callbackHost=viewer.example.invalid
orchard.auth_base=https://auth.example.invalid
orchard.client_id=orchard
orchard.identity_resource=https://pki.example.invalid/identity
orchard.identity_endpoint=https://identity.example.invalid/v1/identity/certificate
orchard.cloud_resource=https://cloud.example.invalid/api
orchard.cloud_grpc=api.example.invalid:443
orchard.relay_issuer=https://api.example.invalid
```

Choose **Sign in with browser** and return to Orchard. Cancel sign-in to
discard an unfinished attempt. Rotation retains the pending attempt in memory.
After process death, start again. A saved session can instead be restored from
the Android Keystore-backed account slot. Do not log redirect URLs.
