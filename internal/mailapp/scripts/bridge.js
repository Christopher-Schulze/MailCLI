function bridgeError(code, message) {
    const error = new Error(message);
    error.bridgeCode = code;
    throw error;
}

let bridgeCancellationPath = "";

function cancellationRequested() {
    return bridgeCancellationPath && Boolean(
        $.NSFileManager.defaultManager.fileExistsAtPath(bridgeCancellationPath)
    );
}

function abortIfCancelled() {
    if (cancellationRequested()) {
        bridgeError("operation_cancelled", "Mail.app operation was cancelled before mutation");
    }
}

// Set immediately before an Apple Event with an effect leaves the bridge;
// every response reports it so the caller can tell whether Mail received it.
let bridgeDispatched = false;

function dispatchEffect(send) {
    abortIfCancelled();
    bridgeDispatched = true;
    send();
}

function verifyMailProcess(processID) {
    ObjC.import("AppKit");
    const running = $.NSRunningApplication.runningApplicationWithProcessIdentifier(processID);
    const bundleIdentifier = safe(() => ObjC.unwrap(running.bundleIdentifier), "");
    if (bundleIdentifier !== "com.apple.mail") {
        bridgeError("mail_process_changed", "Mail.app process identity changed before the Apple Events operation");
    }
}

function readBridgeRequest(path) {
    ObjC.import("Foundation");
    const data = $.NSData.dataWithContentsOfFile(path);
    if (!data) {
        bridgeError("invalid_request", "MailCLI bridge request could not be read");
    }
    const value = $.NSString.alloc.initWithDataEncoding(data, $.NSUTF8StringEncoding);
    if (!value) {
        bridgeError("invalid_request", "MailCLI bridge request is not valid UTF-8");
    }
    return JSON.parse(ObjC.unwrap(value));
}

function safe(read, fallback) {
    try {
        const value = read();
        return value === undefined ? fallback : value;
    } catch (_) {
        return fallback;
    }
}

// observe reads one data property; a failed read keeps the compatibility
// fallback and records the field in target.unobserved, so the caller can
// tell "could not read" from a real empty, false or zero value.
function observe(target, field, read, fallback) {
    try {
        const value = read();
        return value === undefined ? fallback : value;
    } catch (_) {
        target.unobserved = target.unobserved || [];
        target.unobserved.push(field);
        return fallback;
    }
}

function observeDate(target, field, read) {
    const value = observe(target, field, read, null);
    if (value === null || Number.isNaN(value.getTime())) {
        return null;
    }
    return value.toISOString();
}

// enabledAccounts keeps an account whose enabled or id read failed and
// reports the failure instead of dropping it as if it were disabled.
function enabledAccounts(mail) {
    return mail.accounts()
        .map(account => {
            const entry = {object: account};
            const enabled = observe(entry, "enabled", () => account.enabled(), null);
            entry.id = String(observe(entry, "id", () => account.id(), ""));
            entry.name = observe(entry, "name", () => account.name(), "");
            return enabled === false ? null : entry;
        })
        .filter(entry => entry !== null)
        .sort((left, right) => left.id.localeCompare(right.id));
}

function createResolutionContext() {
    return {accounts: null, mailboxes: Object.create(null)};
}

function resolvedAccounts(mail, resolution) {
    if (!resolution) {
        return enabledAccounts(mail);
    }
    if (resolution.accounts === null) {
        resolution.accounts = enabledAccounts(mail);
    }
    return resolution.accounts;
}

function resolveAccount(mail, accountID, resolution) {
    const accounts = resolvedAccounts(mail, resolution);
    const matches = accounts.filter(account => account.id === accountID);
    if (matches.length === 0 && accounts.some(account => account.unobserved && account.unobserved.includes("id"))) {
        bridgeError("mail_error", "an account identifier could not be read; the account may exist");
    }
    if (matches.length === 0) {
        bridgeError("not_found", "enabled account not found");
    }
    if (matches.length > 1) {
        bridgeError("ambiguous_reference", "account reference is ambiguous");
    }
    return matches[0];
}

function resolveMailbox(account, path, resolution) {
    if (!Array.isArray(path) || path.length === 0) {
        bridgeError("invalid_request", "mailbox path is required");
    }

    const cacheKey = account.id + "\u0000" + JSON.stringify(path);
    if (resolution && Object.prototype.hasOwnProperty.call(resolution.mailboxes, cacheKey)) {
        return resolution.mailboxes[cacheKey];
    }

    let mailboxes = account.object.mailboxes();
    let mailbox = null;
    for (let index = 0; index < path.length; index += 1) {
        const name = path[index];
        const names = {};
        const matches = mailboxes.filter(candidate => observe(names, "name", () => candidate.name(), "") === name);
        if (matches.length === 0 && names.unobserved) {
            bridgeError("mail_error", "a mailbox name could not be read; the mailbox may exist");
        }
        if (matches.length === 0) {
            bridgeError("not_found", "mailbox not found");
        }
        if (matches.length > 1) {
            bridgeError("ambiguous_reference", "mailbox path is ambiguous");
        }
        mailbox = matches[0];
        if (index + 1 < path.length) {
            mailboxes = mailbox.mailboxes();
        }
    }
    if (resolution) {
        resolution.mailboxes[cacheKey] = mailbox;
    }
    return mailbox;
}

function messageSummary(message, accountID, mailboxPath) {
    const summary = {account_id: accountID, mailbox_path: mailboxPath, library_id: String(message.id())};
    summary.message_id = observe(summary, "message_id", () => message.messageId(), "");
    summary.subject = observe(summary, "subject", () => message.subject(), "");
    summary.sender = observe(summary, "sender", () => message.sender(), "");
    summary.date_received = observeDate(summary, "date_received", () => message.dateReceived());
    summary.date_sent = observeDate(summary, "date_sent", () => message.dateSent());
    summary.read = observe(summary, "read", () => message.readStatus(), false);
    summary.flagged = observe(summary, "flagged", () => message.flaggedStatus(), false);
    summary.junk = observe(summary, "junk", () => message.junkMailStatus(), false);
    summary.deleted = observe(summary, "deleted", () => message.deletedStatus(), false);
    summary.size = observe(summary, "size", () => message.messageSize(), 0);
    summary.attachment_count = observe(summary, "attachment_count", () => message.mailAttachments().length, 0);
    return summary;
}

function syncMail(mail, request, resolution) {
    if (request.account_id) {
        const account = resolveAccount(mail, request.account_id, resolution);
        dispatchEffect(() => mail.synchronize({with: account.object}));
        return {};
    }
    dispatchEffect(() => mail.checkForNewMail());
    return {};
}

function pageStart(messages, offset, expectedPreviousID) {
    if (!offset) {
        return 0;
    }
    if (offset < 1 || offset > messages.length) {
        bridgeError("stale_cursor", "cursor offset is no longer present");
    }
    const actualPreviousID = String(messages[offset - 1].id());
    if (actualPreviousID !== expectedPreviousID) {
        bridgeError("stale_cursor", "mailbox changed before the cursor");
    }
    return offset;
}

function listMessages(mail, request, resolution) {
    const limit = Number(request.limit);
    if (!Number.isInteger(limit) || limit < 1 || limit > 25) {
        bridgeError("invalid_request", "message page limit must be between 1 and 25");
    }
    const account = resolveAccount(mail, request.account_id, resolution);
    const mailbox = resolveMailbox(account, request.mailbox_path, resolution);
    const messages = mailbox.messages;
    const start = pageStart(messages, request.offset || 0, request.expected_previous_id || "");
    const end = Math.min(start + limit, messages.length);
    const output = [];
    for (let index = start; index < end; index += 1) {
        output.push(messageSummary(messages[index], account.id, request.mailbox_path));
    }
    return {
        messages: output,
        next_offset: end < messages.length && output.length > 0 ? end : null,
        next_previous_id: end < messages.length && output.length > 0
            ? output[output.length - 1].library_id : null
    };
}

function dispatch(mail, request) {
    const resolution = createResolutionContext();
    switch (request.operation) {
    case "accounts.list":
        return {
            accounts: resolvedAccounts(mail, resolution).map(account => {
                const entry = {id: account.id, name: account.name};
                if (account.unobserved) {
                    entry.unobserved = account.unobserved.slice();
                }
                entry.email_addresses = observe(entry, "email_addresses", () => account.object.emailAddresses(), []);
                return entry;
            })
        };
    case "messages.list":
        return listMessages(mail, request, resolution);
    case "mail.sync":
        return syncMail(mail, request, resolution);
    default:
        bridgeError("invalid_request", "unknown MailCLI bridge operation");
    }
}

function bridgeFailure(error) {
    const nativeDetail = String(error.message || error);
    const automationDenied = Number(error.number) === -1743 || nativeDetail.includes("-1743") ||
        nativeDetail.toLowerCase().includes("not authorized to send apple events") ||
        nativeDetail.toLowerCase().includes("not authorised to send apple events");
    let errorCode = "mail_error";
    let errorMessage = "Mail.app Apple Events operation failed";
    if (error.bridgeCode) {
        errorCode = error.bridgeCode;
        errorMessage = error.message;
    } else if (automationDenied) {
        errorCode = "mail_automation_denied";
        errorMessage = "Automation access to Mail is denied; allow the calling host in System Settings > Privacy & Security > Automation";
    }
    return {
        ok: false,
        recovery_required: Boolean(error.recoveryRequired),
        // A denied Apple Event never reached Mail, even inside dispatchEffect.
        dispatched: bridgeDispatched && !automationDenied,
        error: {code: errorCode, message: errorMessage}
    };
}
function run(argv) {
    try {
        if (argv.length !== 2) {
            bridgeError("invalid_request", "request and cancellation paths are required");
        }
        bridgeCancellationPath = argv[1];
        const request = readBridgeRequest(argv[0]);
        abortIfCancelled();
        if (!Number.isInteger(request.mail_pid) || request.mail_pid <= 0) {
            bridgeError("mail_not_running", "Mail.app target process is unavailable");
        }
        verifyMailProcess(request.mail_pid);
        const mail = Application(request.mail_pid);
        verifyMailProcess(request.mail_pid);
        const response = dispatch(mail, request);
        response.ok = true;
        response.error = null;
        response.dispatched = bridgeDispatched;
        return JSON.stringify(response);
    } catch (error) {
        return JSON.stringify(bridgeFailure(error));
    }
}
