# Linux setup and diagnostics

Use the native binary for the host CPU and pin the path for this session. Check `version --json` and the published capabilities. The native mirror needs owner-private local storage and the system CA trust bundle. A first install or binary update preserves account data. Use the verified Linux package when the user requests the companion skill.

Start with `mailcli doctor --json`. Use its `acct_` refs with `--account REF`. Local Doctor inspects storage, CA trust and credential availability without authenticating to a provider. Use `--live` only for authorized endpoint tests. A restore marker failure requires inspection of the preserved store before operations that can write.

Use `accounts setup` for verified IMAP and SMTP settings or app passwords. Use `accounts authorize` with the user's consent and a registered public Google or Microsoft client. Resolve an existing profile with `accounts list --json` and use the current revision for changes. Keep challenges in the local authorization flow. If a registration is unavailable, use an approved package or configure the public client in the private `oauth-registrations.json` file under the MailCLI configuration directory. Microsoft uses device authorization by default and supports `--flow loopback` with the matching desktop-app redirect registration.

Use a desktop Secret Service session or the owner-private encrypted vault. The saved backend governs later operations. For headless automation use a service vault with its named supervisor credential or a dedicated inherited `--unlock-fd` supported by the current command. Provide credential material through the protected local prompt or a dedicated descriptor. Keep a vault's unlock material separate from its ciphertext and backups.

Use `send setup` only for its advertised credential workflow. `accounts remove` disables the profile and retires owned credentials. Show the selected account and revision and obtain confirmation before the change. Use the exact flags in the scoped schema.
