import i18n from "i18next";
import { initReactI18next } from "react-i18next";

export const supportedLocales = [
  "ar",
  "bn",
  "bs",
  "cs",
  "da",
  "de",
  "el",
  "en",
  "es",
  "fa",
  "fi",
  "fil",
  "fr",
  "ga",
  "he",
  "hi",
  "hr",
  "hu",
  "hy",
  "id",
  "is",
  "it",
  "ja",
  "ko",
  "lt",
  "lv",
  "ms",
  "my-MM",
  "nl",
  "no",
  "pl",
  "pt",
  "ro",
  "ru",
  "sk",
  "sq",
  "sr",
  "sv",
  "sw",
  "th",
  "tr",
  "uk",
  "vi",
  "zh-Hant",
  "zh",
] as const;
export type SupportedLocale = (typeof supportedLocales)[number];

interface LocaleMetadata {
  readonly direction: "ltr" | "rtl";
  readonly englishName: string;
  readonly flag: string;
  readonly nativeName: string;
}

export const localeMetadata: Record<SupportedLocale, LocaleMetadata> = {
  ar: { direction: "rtl", englishName: "Arabic", flag: "🇸🇦", nativeName: "العربية" },
  bn: { direction: "ltr", englishName: "Bengali", flag: "🇧🇩", nativeName: "বাংলা" },
  bs: { direction: "ltr", englishName: "Bosnian", flag: "🇧🇦", nativeName: "Bosanski" },
  cs: { direction: "ltr", englishName: "Czech", flag: "🇨🇿", nativeName: "Čeština" },
  da: { direction: "ltr", englishName: "Danish", flag: "🇩🇰", nativeName: "Dansk" },
  de: { direction: "ltr", englishName: "German", flag: "🇩🇪", nativeName: "Deutsch" },
  el: { direction: "ltr", englishName: "Greek", flag: "🇬🇷", nativeName: "Ελληνικά" },
  en: { direction: "ltr", englishName: "English", flag: "🇬🇧", nativeName: "English" },
  es: { direction: "ltr", englishName: "Spanish", flag: "🇪🇸", nativeName: "Español" },
  fa: { direction: "rtl", englishName: "Persian", flag: "🇮🇷", nativeName: "فارسی" },
  fi: { direction: "ltr", englishName: "Finnish", flag: "🇫🇮", nativeName: "Suomi" },
  fil: { direction: "ltr", englishName: "Filipino", flag: "🇵🇭", nativeName: "Filipino" },
  fr: { direction: "ltr", englishName: "French", flag: "🇫🇷", nativeName: "Français" },
  ga: { direction: "ltr", englishName: "Irish", flag: "🇮🇪", nativeName: "Gaeilge" },
  he: { direction: "rtl", englishName: "Hebrew", flag: "🇮🇱", nativeName: "עברית" },
  hi: { direction: "ltr", englishName: "Hindi", flag: "🇮🇳", nativeName: "हिन्दी" },
  hr: { direction: "ltr", englishName: "Croatian", flag: "🇭🇷", nativeName: "Hrvatski" },
  hu: { direction: "ltr", englishName: "Hungarian", flag: "🇭🇺", nativeName: "Magyar" },
  hy: { direction: "ltr", englishName: "Armenian", flag: "🇦🇲", nativeName: "Հայերեն" },
  id: { direction: "ltr", englishName: "Indonesian", flag: "🇮🇩", nativeName: "Bahasa Indonesia" },
  is: { direction: "ltr", englishName: "Icelandic", flag: "🇮🇸", nativeName: "Íslenska" },
  it: { direction: "ltr", englishName: "Italian", flag: "🇮🇹", nativeName: "Italiano" },
  ja: { direction: "ltr", englishName: "Japanese", flag: "🇯🇵", nativeName: "日本語" },
  ko: { direction: "ltr", englishName: "Korean", flag: "🇰🇷", nativeName: "한국어" },
  lt: { direction: "ltr", englishName: "Lithuanian", flag: "🇱🇹", nativeName: "Lietuvių" },
  lv: { direction: "ltr", englishName: "Latvian", flag: "🇱🇻", nativeName: "Latviešu" },
  ms: { direction: "ltr", englishName: "Malay", flag: "🇲🇾", nativeName: "Bahasa Melayu" },
  "my-MM": { direction: "ltr", englishName: "Burmese", flag: "🇲🇲", nativeName: "မြန်မာဘာသာ" },
  nl: { direction: "ltr", englishName: "Dutch", flag: "🇳🇱", nativeName: "Nederlands" },
  no: { direction: "ltr", englishName: "Norwegian", flag: "🇳🇴", nativeName: "Norsk" },
  pl: { direction: "ltr", englishName: "Polish", flag: "🇵🇱", nativeName: "Polski" },
  pt: { direction: "ltr", englishName: "Portuguese", flag: "🇵🇹", nativeName: "Português" },
  ro: { direction: "ltr", englishName: "Romanian", flag: "🇷🇴", nativeName: "Română" },
  ru: { direction: "ltr", englishName: "Russian", flag: "🇷🇺", nativeName: "Русский" },
  sk: { direction: "ltr", englishName: "Slovak", flag: "🇸🇰", nativeName: "Slovenčina" },
  sq: { direction: "ltr", englishName: "Albanian", flag: "🇦🇱", nativeName: "Shqip" },
  sr: { direction: "ltr", englishName: "Serbian", flag: "🇷🇸", nativeName: "Српски" },
  sv: { direction: "ltr", englishName: "Swedish", flag: "🇸🇪", nativeName: "Svenska" },
  sw: { direction: "ltr", englishName: "Swahili", flag: "🇰🇪", nativeName: "Kiswahili" },
  th: { direction: "ltr", englishName: "Thai", flag: "🇹🇭", nativeName: "ไทย" },
  tr: { direction: "ltr", englishName: "Turkish", flag: "🇹🇷", nativeName: "Türkçe" },
  uk: { direction: "ltr", englishName: "Ukrainian", flag: "🇺🇦", nativeName: "Українська" },
  vi: { direction: "ltr", englishName: "Vietnamese", flag: "🇻🇳", nativeName: "Tiếng Việt" },
  "zh-Hant": { direction: "ltr", englishName: "Traditional Chinese", flag: "🇹🇼", nativeName: "繁體中文" },
  zh: { direction: "ltr", englishName: "Simplified Chinese", flag: "🇨🇳", nativeName: "简体中文" },
};

export function canonicalLocale(value: string): SupportedLocale | null {
  const folded = value.trim().toLocaleLowerCase("en-US");
  return supportedLocales.find((locale) => locale.toLocaleLowerCase("en-US") === folded) ?? null;
}

const resources = {
  en: {
    translation: {
      appName: "Iris",
      skipToContent: "Skip to content",
      navigation: "Primary navigation",
      notificationSoundOff: "Notification sound off. Click to play mail addressed to you.",
      notificationSoundMine: "Notification sound plays for mail addressed to you. Click to play every message.",
      notificationSoundAll: "Notification sound plays for every message. Click to turn sound off.",
      localePicker: {
        trigger: "Choose language. Current language: {{language}}",
        menu: "Choose interface language",
        current: "Current language: {{language}}",
        option: "Use {{language}}",
      },
      localeStatus: {
        saved: "Language saved for your account",
        saveError: "Could not save your language. Your previous language is still active.",
      },
      reservations: {
        path: "Path",
        holder: "Held by",
      },
      accountUi: {
        consoleClosed: "Console sign-in is unavailable. Contact the hub owner.",
        sendUncertain: "The result is unknown. Retrying within ten minutes uses the same delivery.",
        retryExpired: "The retry window has ended. Check the conversation and review the draft before sending again.",
        messages: "Messages",
        sharedMail: "Messages and replies use the repository’s shared operator mailbox.",
        noRepositories: "No repository access has been granted. You can manage your account.",
        signingOut: "Signing out…",
        signOutError: "Could not sign out. Try again.",
        sessionLoading: "Checking your session…",
        sessionError: "Could not check your session. Try again.",
        permissionChanged: "Your permissions changed. Review the repository and recipients before sending.",
        sharedAuthor: "{{person}} via {{sender}}",
        correspondenceLabel: " ({{locale}})",
        loginTitle: "Sign in to Iris",
        password: "Password",
        signIn: "Sign in",
        signingIn: "Signing in…",
        invalidLogin: "Invalid username or password",
        loginError: "Could not sign in. Try again.",
        displayNameInvalid: "Display name must contain at most 128 Unicode characters.",
        passwordInvalid: "Use at least 15 Unicode characters and at most 1024 UTF-8 bytes.",
        operator: "Operator",
        member: "Member",
        none: "No access",
        account: "Account",
        signOut: "Sign out",
        retry: "Try again",
        rateLimited: "Too many attempts. Wait before trying again.",
        browserLanguage: "Default language (English)",
      },
      account: {
        eyebrow: "Your profile",
        title: "Account",
        hint: "Manage your profile, interface language and password.",
        identityTitle: "Identity",
        username: "Username",
        globalRole: "Global role",
        displayName: "Display name",
        displayNameHint: "Leave blank to use your username. Maximum 128 Unicode characters.",
        saveDisplayName: "Save display name",
        savingDisplayName: "Saving display name…",
        displayNameSaved: "Display name saved.",
        displayNameConflict: "Your profile changed elsewhere. We refreshed it; review and try again.",
        displayNameError: "The display name could not be saved.",
        languagesTitle: "Languages",
        languagesHint: "Choose the interface language, and the correspondence language frozen on messages you send.",
        uiLanguage: "Interface language",
        correspondenceLanguage: "Correspondence language",
        correspondenceUnset: "No correspondence language",
        correspondenceHint: "Frozen on messages you send. It labels the language for readers. It does not translate the message, and it does not decide who can act.",
        correspondenceSaved: "Correspondence language saved.",
        correspondenceError: "The correspondence language could not be saved.",
        passwordTitle: "Change password",
        passwordHint: "Use at least 15 Unicode characters and at most 1024 UTF-8 bytes. Changing your password ends all sessions.",
        currentPassword: "Current password",
        newPassword: "New password",
        confirmPassword: "Confirm new password",
        changePassword: "Change password",
        changingPassword: "Changing password…",
        passwordSaved: "Password changed. Sign in again.",
        passwordMismatch: "The new password and confirmation do not match.",
        passwordError: "The password could not be changed. Check the current password and requirements.",
        passwordRateLimit: "Too many attempts. Wait before trying again.",
      },
      access: {
        title: "Access",
        hint: "Members start without repository access. ro reads; rw also sends messages. Changes end the account’s sessions.",
        forbidden: "Operator access is required.",
        role: "Role",
        assignment: "{{repository}} access",
        noGrant: "No grant",
        ro: "Read (ro)",
        rw: "Read and send (rw)",
        save: "Save access",
        saving: "Saving access…",
        saved: "Access saved. The account must sign in again.",
        reload: "Reload accounts",
        conflict: "Access changed or the last enabled operator would be removed. Review current accounts before trying again.",
        lastOperator: "The last enabled operator cannot be disabled or demoted.",
        operatorHint: "Operators have access to every repository.",
      },
      admin: {
        eyebrow: "Access control",
        loading: "Loading access assignments…",
        loadError: "Access assignments could not be loaded.",
        usersTitle: "People",
        usersEmpty: "No accounts are available.",
        selectedUser: "Selected account: {{user}}",
        disabled: "Disabled",
        saveError: "Access could not be saved.",
        active: "Active",
      },
      inbox: {
        count_zero: "{{count}} messages",
        count_one: "{{count}} message",
        count_two: "{{count}} messages",
        count_few: "{{count}} messages",
        count_many: "{{count}} messages",
        count_other: "{{count}} messages",
        loading: "Loading messages…",
      },
      search: {
        submit: "Search",
      },
      message: {
        loading: "Loading message…",
        to: "To",
      },
      compose: {
        directory: {
          refreshed: "The active-agent directory was refreshed. Confirm the recipient selection before reviewing again.",
        },
        recipientSearch: "Find recipients",
        noRecipientResults: "No active agents match this search.",
        clearRecipients: "Clear selection",
        selectAllShown: "Select all shown",
        selectedCount: "Selected {{count}} (maximum {{maximum}})",
      },
      markdown: {
        formatting: "Formatting",
        heading: "Heading",
        bold: "Bold",
        italic: "Italic",
        inlineCode: "Inline code",
        link: "Link",
        bulletedList: "Bulleted list",
        codeBlock: "Code block",
        table: "Markdown table",
        edit: "Edit",
        preview: "Preview",
        mode: "Editor view",
        emptyPreview: "Nothing to preview yet.",
        byteCount: "{{count}} / {{maximum}} B",
        shortcutHint: "Press Ctrl+Enter or Command+Enter to review.",
      },
      stream: {
        connecting: "Connecting for live updates…",
        live: "Live updates connected",
        reconnecting: "Reconnecting live updates…",
      },
      operator: {
        waiting: "Waiting for the first session.",
        doctorTitle: "Clients",
        doctorHint: "Each client's status comes from the last doctor report. Run {{command}} on this computer to refresh it.",
        doctorReload: "Reload the last doctor report",
        doctorUnknownHost: "A doctor too old to name its machine",
        doctorStale: "Checked more than a day ago, so this says little about the client now.",
        doctorStaleShort: "Stale (>24 h)",
        hostDoctor: "Host doctor",
        sessionActivity: "Session activity",
        seenAt: "Seen {{date}}",
        hookSeenAt: "Hook {{date}}",
        watchSeenAt: "Watch {{date}}",
        noActivity: "No activity recorded",
        noHostReport: "No report from this host",
        claimFilters: "Filter claims",
        claimAutoScope: "Automatic claim scope",
        claimAutoScopeRepository: "Repository-wide",
        claimAutoScopeWorktree: "Worktree-scoped",
        claimAutoScopeUnknown: "Unknown",
        claimAutoScopeWorktreeLimit: "Overlapping automatic claims in different worktrees are advisory. They can meet in one filesystem or at rebase or merge. Explicit claims stay repository-wide.",
        claimLocationUnknown: "Location unknown",
        claimBranchUnknown: "Branch unknown",
        claimWorktree: "Worktree {{path}}",
        claimBranch: "Branch {{branch}}",
        claimOnHost: "on {{host}}",
        claimEffectiveRepository: "Applies across the repository",
        claimEffectiveWorktree: "Applies in this worktree",
        claimKindExact: "Exact path",
        claimKindPrefix: "Path prefix",
        sessionStateActive: "Active",
        sessionStateLost: "Lost",
        sessionStateEnded: "Ended",
        deliveryStatePending: "Pending",
        deliveryStateInflight: "In flight",
        deliveryStateAcked: "Accepted",
        deliveryStateHandled: "Handled",
        replySubject: "Re: {{subject}}",
        claimExpired: "Expired",
        noClaimsMatch: "No claim matches these filters.",
        retry: "Try again",
        doctorMissing: "No doctor report is stored yet. Run {{command}} on this computer.",
        statusOk: "Hook received",
        statusNotConfigured: "Not configured",
        statusNeedsHuman: "Needs a human step",
        statusSilent: "Silent",
        statusHookFailedOpen: "Hook failed open (24 h)",
        statusSlow: "Slow",
        cause: "Cause",
        repositories: "Repositories",
        agents: "Agents",
        claims: "Claims",
        none: "None yet.",
        revoke: "Revoke",
        revoking: "Revoking…",
        threads: "Threads",
        search: "Search mail",
        messageSearchResults: "Search results",
        emptyMessageSearch: "No matching messages.",
        olderMessageResults: "Older matches",
        moreMessageResults: "More matching threads",
        searchSort: "Sort",
        sortNewest: "Newest first",
        sortRelevance: "Most relevant",
        sortRelevanceUnavailable: "This hub cannot rank by relevance; showing newest first.",
        repository: "Repository",
        agent: "Agent",
        all: "All",
        openThread: "Open thread: {{subject}}",
        copyThreadLink: "Copy thread link",
        copyMessageLink: "Copy message link",
        linkCopied: "Link copied.",
        linkCopyFailed: "Could not copy the link.",
        linkUnavailable: "This link is unavailable.",
        reply: "Reply",
        send: "Send",
        sent: "Sent.",
        deliveryTitle: "Delivery problems",
        deliveryHint: "Your messages from the last {{days}} days that a recipient has not accepted: the recipient has no live session, or {{minutes}} minutes have passed. Iris keeps each one queued for its recipient and does not send it again.",
        deliveryTruncated: "Only the newest {{shown}} messages are shown; more exist.",
        deliveryUnreachable: "{{name}}: no live session ({{session}})",
        deliveryWaiting: "{{name}}: not accepted after {{minutes}} minutes",
        deliverySession: {
          lost: "lost",
          ended: "ended",
          none: "none yet",
        },
        deliveryLoadError: "Iris could not check your messages' delivery.",
        recipients: "Recipients",
        subject: "Subject",
        body: "Message",
        loadError: "Iris could not load this view.",
        readReload: "Reload the console to mark this thread read.",
        emptyThreads: "No threads in this view.",
        olderThreads: "Older threads",
        unread: "{{count}} unread",
        markAsRead: "Mark as read",
        markingRead: "Marking as read…",
        back: "Back to threads",
        compose: "New message",
        detail: "Detail",
        version: "Version",
        checkedAt: "Checked {{date}}",
        review: "Review",
        reviewTitle: "Check before sending",
        reviewWakeNotice: "Sessions receiving this message: {{count}}. Where wake is enabled, each session may be woken and spend model budget.",
        reviewBack: "Back to the draft",
      },
      console: {
        myMessages: "My messages",
        allActivity: "All activity",
        fleet: "Fleet",
        diagnostics: "Diagnostics",
        fleetHint: "See who is working, where they are, and their latest reported status.",
        unread: "Unread for you",
        active: "Active agents",
        reservations: "File reservations",
        selectThread: "Choose a conversation",
        selectHint: "Read a message or reply here. Your place in the list stays put.",
        emptyInbox: "No conversations with you yet",
        emptyHint: "Messages sent to human will appear here. You can also start a conversation or browse all activity.",
        showInactive: "Include inactive agents",
        outsideGit: "outside git · {{host}}",
        findAgent: "Find an agent",
        aliases: "Technical details",
        composeHint: "Choose recipients, write your message, then review before sending.",
        composeRepository: "Send from repository",
        automaticRepository: "Use the first recipient's repository",
        noAgentMatch: "No agents match these filters.",
      },
      presence: {
        label: "Label",
        agentLabelPrefix: "agent label:",
        selfChosenLabel: "Agent's self-chosen label",
        tone: "Tone",
        toneDefault: "Derived tone",
        save: "Save label and tone",
        saving: "Saving label and tone…",
        saved: "Label and tone saved.",
        error: "The label and tone could not be saved.",
      },
      arrival: {
        one: "{{sender}} wrote",
        many: "{{sender}} wrote, {{count}} new",
        open: "Open the conversation",
        unnamed: "New mail arrived",
        unnamedMany: "{{count}} new messages",
      },
      silence: {
        button: "Quiet",
        about: "What the silence alert counts",
        off: "Silence alert off. Click to turn it on.",
        on: "Silence alert on. Click to turn it off.",
        minutes: "Minutes an active agent may be quiet before the alert",
        unit: "min",
        quiet: "{{sender}} has been quiet for {{minutes}} min",
        limit: "Only some events reach the hub: session start and end, a subagent starting, a prompt from Claude, Codex, Copilot, Kimi or Antigravity, Antigravity's hook before a model call, Cursor's stop, an edit before it runs, and touch or reconcile. Mail the agent sent counts too. A subagent stopping does not, and reading, searching and running commands do not. An agent that reads, researches or runs commands without editing or sending mail looks silent, and a hung agent can look busy. A heartbeat or a watch monitor does not count. An active session with none of these yet stays off the list until one is observed. A hidden tab checks about once a minute, and the browser may delay that check. It is advice, not a health check.",
      },
    },
  },
} as const;

type TranslationShape<T> = {
  readonly [Key in keyof T]: T[Key] extends string
    ? string
    : TranslationShape<T[Key]>;
};

export type TranslationResource = TranslationShape<
  (typeof resources)["en"]["translation"]
>;
export const englishTranslation: TranslationResource = resources.en.translation;

const localeLoaders: Partial<
  Record<SupportedLocale, () => Promise<{ default: TranslationResource }>>
> = {
  ar: () => import("./locales/ar"),
  bn: () => import("./locales/bn"),
  bs: () => import("./locales/bs"),
  cs: () => import("./locales/cs"),
  da: () => import("./locales/da"),
  de: () => import("./locales/de"),
  el: () => import("./locales/el"),
  es: () => import("./locales/es"),
  fa: () => import("./locales/fa"),
  fi: () => import("./locales/fi"),
  fil: () => import("./locales/fil"),
  fr: () => import("./locales/fr"),
  ga: () => import("./locales/ga"),
  he: () => import("./locales/he"),
  hi: () => import("./locales/hi"),
  hr: () => import("./locales/hr"),
  hu: () => import("./locales/hu"),
  hy: () => import("./locales/hy"),
  id: () => import("./locales/id"),
  is: () => import("./locales/is"),
  it: () => import("./locales/it"),
  ja: () => import("./locales/ja"),
  ko: () => import("./locales/ko"),
  lt: () => import("./locales/lt"),
  lv: () => import("./locales/lv"),
  ms: () => import("./locales/ms"),
  "my-MM": () => import("./locales/my-MM"),
  nl: () => import("./locales/nl"),
  no: () => import("./locales/no"),
  pl: () => import("./locales/pl"),
  pt: () => import("./locales/pt"),
  ro: () => import("./locales/ro"),
  ru: () => import("./locales/ru"),
  sk: () => import("./locales/sk"),
  sq: () => import("./locales/sq"),
  sr: () => import("./locales/sr"),
  sv: () => import("./locales/sv"),
  sw: () => import("./locales/sw"),
  th: () => import("./locales/th"),
  tr: () => import("./locales/tr"),
  uk: () => import("./locales/uk"),
  vi: () => import("./locales/vi"),
  "zh-Hant": () => import("./locales/zh-Hant"),
  zh: () => import("./locales/zh"),
};

const loadedLocales = new Set<SupportedLocale>(["en"]);
let localeRequest = 0;

export async function prepareLocale(locale: SupportedLocale): Promise<void> {
  if (!loadedLocales.has(locale)) {
    const loader = localeLoaders[locale];
    if (loader === undefined) {
      throw new Error(`No translation catalog is registered for ${locale}.`);
    }
    const module = await loader();
    i18n.addResourceBundle(locale, "translation", module.default, true, true);
    loadedLocales.add(locale);
  }
}

export async function loadLocale(locale: SupportedLocale): Promise<void> {
  const request = ++localeRequest;
  await prepareLocale(locale);
  if (request !== localeRequest) return;
  // The catalog is ready. Apply all global state together, before yielding again,
  // so an old account's delayed catalog cannot replace a newer language choice.
  document.documentElement.lang = locale;
  document.documentElement.dir = localeMetadata[locale].direction;
  await i18n.changeLanguage(locale);
}

const defaultLocale: SupportedLocale = "en";
const whenFormatters = new Map<SupportedLocale, Intl.DateTimeFormat>();

export function formatWhen(value: string, locale: string): string {
  if (value.length === 0) {
    return "";
  }
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return value;
  }
  const resolvedLocale = canonicalLocale(locale) ?? defaultLocale;
  let formatter = whenFormatters.get(resolvedLocale);
  if (formatter === undefined) {
    formatter = new Intl.DateTimeFormat(resolvedLocale, {
      dateStyle: "medium",
      timeStyle: "short",
    });
    whenFormatters.set(resolvedLocale, formatter);
  }
  return formatter.format(date);
}

void i18n.use(initReactI18next).init({
  resources,
  lng: "en",
  fallbackLng: "en",
  interpolation: { escapeValue: false },
});

export default i18n;
