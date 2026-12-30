import { defineDict, type Dictionary } from "@/lib/i18n";

/**
 * settings — the Settings page: the language switcher, API tokens, webhook
 * endpoints, configuration export/import, and About. (The maintenance-window
 * list and its strings moved to dict/alerting.ts with the section, M3-14.)
 *
 * The switcher's own section came first, with the i18n foundation, for the
 * obvious reason: the switch has to be translated by the thing it switches, or
 * the one control an operator reaches for after picking Russian is the one
 * control still in English. The rest was added here, key by key, when the
 * manage pages were translated.
 *
 * The two language NAMES are not in this table — see LANGUAGE_OPTIONS in
 * pages/settings.tsx for why.
 *
 * ── what stays English ────────────────────────────────────────────────────
 *   - Webhook EVENT ids (`incident.created`, `alert.fired`). They are the
 *     wire values the checkbox group writes and the payload carries.
 *   - A token's name, its owner subject id and the minted secret itself.
 *     Operator bytes and server bytes; neither is prose.
 *   - `lastStatus` on an endpoint row. The delivery ladder wrote that string
 *     ("ok", "failed: 502"); this page picks its colour and prints it.
 *   - Config keys and route paths inside a sentence: database.dsnFile,
 *     console.retention.*, console.webhooks.encryptionKey, GET /api/v1/config.
 *   - Every problem+json detail, and every per-item `reason` in an import
 *     result. The server named the item and said why in one sentence.
 *   - The auth MODE and the role name in About. Both are config values.
 */

const en = {
  /* ── language ──────────────────────────────────────────────────────────── */
  "language.title": "Language",
  "language.description":
    "The console's interface language. It applies immediately and is remembered in this browser. " +
    "Text that comes from the server — node and target names, metric names, API messages — is never translated.",
  /* The radiogroup's accessible name. "Interface language", not "Language":
     the visible heading already says Language, and a screen-reader user
     arrowing onto the control needs to hear WHICH language is being set. */
  "language.aria": "Interface language",

  /* ── page chrome ───────────────────────────────────────────────────────── */
  "title": "Settings",
  "description": "Local users, API tokens, webhook endpoints, configuration export/import, and what this console is running as.",
  /* The "?" by the title (M7-5); the docs page is docs/console/settings. */
  "help.body":
    "The console's own administration page. " +
    "Sections appear per permission: local users (auth.mode=local only), API tokens, webhook endpoints and configuration export/import are admin-only in the built-in roles, while Language and About are visible to everyone. " +
    "About reports what this instance runs as — auth mode, your roles and subject, the console build, and whether the controller, Prometheus and the database are configured. " +
    "Maintenance windows are not here: they live on the Alerting page.",
  "loading": "Loading…",
  "cancel": "Cancel",
  "nothing.title": "Your role can view none of the console's settings.",
  "nothing.body":
    "Local users need users:manage, API tokens need tokens:manage, webhook endpoints need webhooks:manage, and " +
    "configuration export/import needs settings:write, all four admin-only in the built-in roles. Maintenance windows are managed on the Alerting " +
    "page. What is below is everything this role can read here.",

  /* ── webhooks ──────────────────────────────────────────────────────────── */
  "webhooks.heading": "Webhooks",
  "webhooks.listAria": "Webhook endpoints",
  /* ui/pager.tsx's noun for this list. */
  "webhooks.subject": "endpoints",
  "webhooks.blurb":
    "Outbound endpoints the console signs and POSTs incident events to. Delivery is asynchronous with a retry " +
    "ladder, so the last outcome below is what actually happened, not what was attempted.",
  "webhooks.empty": "No endpoints yet. Nothing is being notified.",
  /* The second line of the empty slate: what the list will hold once it holds
     anything. The first line is the sentence above, unchanged. */
  "webhooks.empty.body":
    "Each endpoint you create appears here with its URL, the events it subscribes to and the outcome of its last delivery.",
  "webhooks.unavailable": "Webhooks are unavailable",
  "webhooks.new": "New endpoint",
  /* The ghost button beside a failed list read; it re-runs the same query. */
  "error.retry": "Retry",
  "webhooks.form.edit": "Edit {name}",
  "webhooks.form.create": "New endpoint",
  "webhooks.form.name": "Name",
  "webhooks.form.url": "URL",
  "webhooks.form.urlKeep": "Shown without its path and query, which can hold the credential. Leave it to keep the stored URL; a full URL replaces it.",
  "webhooks.form.events": "Events",
  "webhooks.form.enabled": "Enabled",
  "webhooks.form.secret": "Secret",
  "webhooks.form.secretKeep": "Leave blank to keep the current secret. Typing here replaces it.",
  "webhooks.form.secretNew": "Required — every delivery is signed with it. It is never shown again.",
  "webhooks.form.secretRequired":
    "A secret is required: every delivery is signed, so an endpoint without one cannot exist.",
  /* The console's own words for the basics, so a draft missing three of them
     hears about all three at once instead of one per round trip. The SERVER's
     texts are still what render for anything it refuses — these only cover the
     cases a browser can be certain about. */
  "webhooks.form.nameRequired": "A name is required.",
  "webhooks.form.nameCharset": "The name may only use lowercase letters, digits and hyphens.",
  "webhooks.form.urlRequired": "A URL is required.",
  "webhooks.form.urlScheme": "The URL must start with http:// or https://.",
  "webhooks.form.eventsRequired": "Pick at least one event; an endpoint that listens for nothing is never called.",
  /* The format option values are wire ids and stay English in the payload; the labels are prose. */
  "webhooks.form.format": "Format",
  "webhooks.form.format.generic": "Generic (kconmon-ng JSON)",
  "webhooks.form.format.slack": "Slack",
  "webhooks.form.format.telegram": "Telegram",
  "webhooks.form.format.alertmanager": "Alertmanager",
  "webhooks.form.formatHint.generic":
    "kconmon-ng's own JSON, signed with X-Kconmon-Signature: for a receiver written against the delivery contract.",
  "webhooks.form.formatHint.slack":
    "A Slack incoming webhook (Mattermost and Rocket.Chat accept it too): one line with the state, the object and a console link. " +
    "Slack does not check the signature, but the secret is still required.",
  "webhooks.form.formatHint.telegram":
    "A Telegram bot: the URL is https://api.telegram.org/bot<token>/sendMessage and the chat ID is the chat the bot posts to. " +
    "The secret is still required.",
  "webhooks.form.formatHint.alertmanager":
    "The Alertmanager webhook payload (version 4), one alert per delivery, for tools that already read Alertmanager webhooks.",
  "webhooks.form.chatId": "Chat ID",
  "webhooks.form.chatIdRequired":
    "A chat ID is required for Telegram: the numeric chat id (negative for groups and channels) or @channelusername.",
  "webhooks.form.chatIdFormat":
    "The chat ID is a number (negative for groups and channels) or an @username of 4-32 letters, digits and _.",
  "webhooks.form.save": "Save endpoint",
  "webhooks.form.createButton": "Create endpoint",
  "webhooks.form.discard": "Discard changes",
  "webhooks.form.discardConfirm": "Discard the changes?",
  "webhooks.form.keepEditing": "Keep editing",
  "webhooks.form.failed": "Failed to save the endpoint",
  "webhooks.row.enabled": "enabled",
  "webhooks.row.disabled": "disabled",
  "webhooks.row.signed": "signed",
  "webhooks.row.noSecret": "no secret",
  "webhooks.row.test": "Send test to {name}",
  "webhooks.row.edit": "Edit {name}",
  "webhooks.row.delete": "Delete {name}",
  "webhooks.row.confirmDelete": "Confirm delete {name}",
  /* The VISIBLE half of each row action is the verb alone; the sentences
     above stay as the accessible name and the title. */
  "webhooks.row.test.verb": "Test",
  "webhooks.row.edit.verb": "Edit",
  "webhooks.row.delete.verb": "Delete",
  "webhooks.row.confirmDelete.verb": "Confirm delete",
  /* lastStatus is empty until the ladder has tried once. One muted sentence,
     not an em-dash pill beside an em-dash stamp. */
  "webhooks.row.neverDelivered": "never delivered",
  "webhooks.row.queued": "Test queued; the outcome lands on this row.",
  "webhooks.row.deleteFailed": "Failed to delete the endpoint",
  "webhooks.row.testFailed": "Failed to enqueue the test delivery",
  "webhooks.row.failures": "{count} consecutive {word}",
  /* The `.one` slot said "failures" too, so a single bad delivery announced
     itself as "1 consecutive failures". English needs the singular here. */
  "count.failures.one": "failure",
  "count.failures.few": "failures",
  "count.failures.many": "failures",

  /* ── API tokens ────────────────────────────────────────────────────────── */
  "tokens.heading": "API tokens",
  "tokens.listAria": "API tokens",
  "tokens.subject": "tokens",
  "tokens.blurb":
    "Bearer tokens for calling this API without a session. The console stores a hash, never the token, so the " +
    "secret below is shown once at creation and cannot be recovered afterwards — a lost one is replaced, not read.",
  "tokens.empty": "No tokens. Nothing is calling this API with one.",
  "tokens.empty.body": "Each token you mint appears here with its owner, when it was last used and when it expires.",
  "tokens.unavailable": "API tokens are unavailable",
  "tokens.new": "New token",
  "tokens.form.create": "New token",
  "tokens.form.name": "Name",
  "tokens.form.nameHelp": "What this token is for. It is what the list and the audit log show instead of the secret.",
  "tokens.role":
    "A token acts with the console's default role (console.auth.defaultRole), not yours. With no default role set, " +
    "every route that needs a permission answers it 403.",
  "tokens.form.expires": "Expires",
  /* datetime-local, so the operator types a LOCAL wall clock; the request
     carries the instant it names. */
  "tokens.form.expiresHelp": "Optional. Left empty, the token is valid until it is revoked.",
  "tokens.form.expiresNotSet": "No expiry",
  "tokens.form.expiresClear": "Clear",
  "tokens.form.expiresClearAria": "Clear the expiry",
  "tokens.form.pastExpiry": "The expiry must be in the future; a token that has already expired can never authenticate.",
  "tokens.form.nameRequired": "A token needs a name — it is the only thing the list can show.",
  "tokens.form.badExpiry": "That expiry is not a time this page can read.",
  "tokens.form.createButton": "Create token",
  "tokens.form.failed": "Failed to create the token",
  /* The one-time secret. It is the server's own bytes and is printed verbatim. */
  "tokens.secret.title": "Copy {name} now — this is the only time it is shown.",
  "tokens.secret.aria": "The new token's secret",
  "tokens.secret.copy": "Copy token",
  "tokens.secret.copied": "Token copied.",
  "tokens.secret.noClipboard": "This browser gave the page no clipboard — select the token above and copy it.",
  "tokens.secret.refused": "The browser refused the copy — select the token above and copy it.",
  "tokens.secret.dismiss": "I have saved it",
  /* The token table's column headers. */
  "tokens.head.name": "Name",
  "tokens.head.owner": "Owner",
  "tokens.head.created": "Created",
  "tokens.head.lastUsed": "Last used",
  "tokens.head.expires": "Expires",
  "tokens.head.state": "State",
  /* Visually hidden: the column holds one verb per row, which names itself. */
  "tokens.head.actions": "Actions",
  "tokens.lastUsed.never": "never used",
  "tokens.expires.none": "no expiry",
  "tokens.state.active": "active",
  "tokens.revoked": "revoked",
  "tokens.expired": "expired",
  "tokens.row.delete": "Revoke {name}",
  "tokens.row.confirmDelete": "Confirm revoke {name}",
  "tokens.row.deleteFailed": "Failed to revoke the token",
  /* A spent token is DELETED, not revoked — two different acts, so two
     different words. Revoking ends a live credential; deleting removes a row
     that already authenticates nothing. */
  "tokens.row.purge": "Delete {name}",
  "tokens.row.confirmPurge": "Confirm delete {name}",
  "tokens.row.purgeFailed": "Failed to delete the token",
  /* The VISIBLE half of the row's one action; the sentence with the name in
     it stays as the accessible name and the title. */
  "tokens.row.delete.verb": "Revoke",
  "tokens.row.confirmDelete.verb": "Confirm revoke",
  "tokens.row.purge.verb": "Delete",
  "tokens.row.confirmPurge.verb": "Confirm delete",
  "tokens.row.purgeHint": "This token can no longer authenticate anything. Deleting removes the row for good.",

  /* The three surfaces named in About's closing paragraph. The SAME words
     dict/chrome.ts's sidebar uses — one surface, one name. */
  "link.investigate": "Incidents",
  "link.explore": "Metrics",
  "link.alerting": "Alerting",

  /* ── export / import ───────────────────────────────────────────────────── */
  "bundle.heading": "Configuration export / import",
  "bundle.blurb":
    "Targets, check definitions, schedules, alert rules, webhook endpoints and maintenance windows — what was " +
    "declared, never what was observed. With rbac:manage the bundle also carries custom ROLES (bindings are " +
    "exported for the record and never imported: a binding names a person in the source console's identity " +
    "namespace). Every section applies only if you hold the permission its own page requires. Webhook endpoints " +
    "are NOT created by an import: a bundle never carries a secret and an endpoint cannot exist without one. " +
    "Create the endpoint here first, then import to apply the bundle's url, events and enabled flag.",
  "bundle.export": "Export configuration",
  "bundle.exportFailed": "Failed to export the configuration",
  "bundle.exportOmitted":
    "Exported without these sections: {sections}. This account cannot read them, and importing the file leaves " +
    "them as they are.",
  "bundle.field": "Configuration bundle",
  "bundle.choose": "Choose bundle…",
  "bundle.noFile": "No file chosen",
  "bundle.dryRunNote":
    "Choosing a file runs a dry run immediately: it writes nothing and predicts, per collection, exactly what " +
    "Apply would do.",
  "bundle.apply": "Apply import",
  "bundle.importRefused": "The import was refused",
  "bundle.notJson": "That file is not valid JSON. A configuration bundle is the JSON this page exports.",
  "bundle.notObject": "That file is valid JSON but not a bundle: a bundle is a JSON object.",
  "bundle.versionMismatch":
    "This console reads bundle version {expected}; that file declares {found}. Importing the part this build " +
    "recognises would be a partial restore presented as a complete one, so it is refused.",
  "bundle.dryRun": "Dry run — nothing was written.",
  "bundle.applied": "Applied — these writes happened.",
  "bundle.table.aria": "Import result by collection",
  "bundle.col.collection": "Collection",
  "bundle.col.created": "Created",
  "bundle.col.updated": "Updated",
  "bundle.col.unchanged": "Unchanged",
  "bundle.col.skipped": "Skipped",
  "bundle.errors": "Errors",
  "bundle.warnings": "Warnings",
  "collection.targets": "Targets",
  "collection.checkDefinitions": "Check definitions",
  "collection.checkSchedules": "Check schedules",
  "collection.alertRules": "Alert rules",
  "collection.webhooks": "Webhooks",
  "collection.maintenanceWindows": "Maintenance windows",
  "collection.rbacRoles": "Custom roles",
  "collection.rbacBindings": "Role bindings",
  "collection.rbac": "Access control",

  /* ── About ─────────────────────────────────────────────────────────────── */
  "about.heading": "About this console",
  "about.authMode": "Auth mode",
  "about.roles": "Your roles",
  "about.subject": "Your subject",
  "about.version": "Console build",
  "about.commit": "Commit",
  "about.controller": "Controller",
  "about.prometheus": "Prometheus",
  "about.database": "Database",
  "about.configured": "configured",
  "about.notConfigured": "not configured",
  /* Russian agrees the participle with the SUBJECT's gender, so one word
     cannot serve all three facts: «Контроллер настроен» but «База данных
     настроена». English has no such agreement, which is exactly why the single
     key survived this long. */
  "about.configured.f": "configured",
  "about.notConfigured.f": "not configured",
  /* The Links row: the site the "?" dialogs already point at, its release
     notes and the source, reachable without first opening a page's help. */
  "about.links": "Links",
  "about.links.docs": "Documentation",
  "about.links.releaseNotes": "Release notes",
  "about.links.source": "Source on GitHub",
  "about.anonymous":
    "Anonymous mode: every unauthenticated request is the {role} role (console.auth.anonymous.role). There is no " +
    "sign-in.",
  /* {days} is console.database.retentionDays, straight from GET /api/v1/config. */
  "about.retention":
    "Retention: the database keeps {days} days of history (console.database.retentionDays), and the pruner logs " +
    "what it swept.",
  "about.retention.off":
    "Retention: pruning is disabled (console.database.retentionDays: 0) — history is kept until removed by hand.",
  "about.maintenance":
    "Maintenance windows are declared where they explain something — on {investigate} and {explore}, next to the " +
    "chart they cover — and the full list, future windows included, is managed on {alerting}, beside the signals " +
    "a window mutes. Roles and role bindings are not administered from this console at all; API tokens are, in " +
    "the section above.",
} as const;

export type SettingsKey = keyof typeof en;

export const settingsDict: Dictionary<SettingsKey> = defineDict(en, {
  "language.title": "Язык",
  "language.description":
    "Язык интерфейса. Переключается сразу и запоминается в этом браузере. Всё, что приходит с сервера, " +
    "остаётся как есть: имена узлов и целей, названия метрик, сообщения API.",
  "language.aria": "Язык интерфейса",

  "title": "Настройки",
  "description":
    "Локальные пользователи, токены API, точки доставки вебхуков, экспорт и импорт конфигурации, а также то, на чём эта консоль работает.",
  "help.body":
    "Собственная административная страница консоли. " +
    "Разделы появляются по правам: локальные пользователи (только в auth.mode=local), токены API, точки доставки вебхуков и экспорт с импортом конфигурации во встроенных ролях доступны только администратору, а язык и «Об этой консоли» видны всем. " +
    "«Об этой консоли» показывает, на чём работает этот экземпляр: режим аутентификации, ваши роли и субъект, сборку консоли и настроены ли контроллер, Prometheus и база данных. " +
    "Окон работ здесь нет — они живут на странице «Оповещения».",
  "loading": "Загрузка…",
  "cancel": "Отмена",
  "nothing.title": "Эта роль не видит ни одного раздела настроек.",
  "nothing.body":
    "Локальным пользователям нужно users:manage, токенам API tokens:manage, точкам вебхуков webhooks:manage, " +
    "экспорту и импорту конфигурации settings:write; все четыре во встроенных ролях достались только admin. Окна работ ведутся на странице " +
    "«Оповещения». Ниже всё, что эта роль здесь прочитает.",

  "webhooks.heading": "Вебхуки",
  "webhooks.listAria": "Точки доставки вебхуков",
  "webhooks.subject": "Точки доставки",
  "webhooks.blurb":
    "Исходящие точки: консоль подписывает событие инцидента и отправляет его POST-ом. Доставка асинхронная, с " +
    "лестницей повторов, поэтому последний исход в строке говорит, чем всё кончилось, а не что было предпринято.",
  "webhooks.empty": "Точек пока нет. Никого не уведомляем.",
  "webhooks.empty.body":
    "Каждая созданная точка появится здесь с URL, событиями, на которые она подписана, и исходом последней доставки.",
  "webhooks.unavailable": "Вебхуки недоступны",
  "webhooks.new": "Новая точка",
  "error.retry": "Повторить",
  "webhooks.form.edit": "Изменить {name}",
  "webhooks.form.create": "Новая точка",
  "webhooks.form.name": "Имя",
  "webhooks.form.url": "URL",
  "webhooks.form.urlKeep": "Показан без пути и параметров: в них бывает ключ доступа. Оставьте как есть, и сохранённый URL останется; полный URL его заменит.",
  "webhooks.form.events": "События",
  "webhooks.form.enabled": "Включено",
  "webhooks.form.secret": "Секрет",
  "webhooks.form.secretKeep": "Оставьте пустым, и текущий секрет останется на месте. Впишете сюда своё, он заменится.",
  "webhooks.form.secretNew": "Обязателен: им подписывается каждая доставка. Больше вы его не увидите.",
  "webhooks.form.secretRequired":
    "Нужен секрет: каждая доставка подписывается, поэтому точки без секрета не бывает.",
  "webhooks.form.nameRequired": "Имя обязательно.",
  "webhooks.form.nameCharset": "В имени допустимы только строчные латинские буквы, цифры и дефис.",
  "webhooks.form.urlRequired": "URL обязателен.",
  "webhooks.form.urlScheme": "URL должен начинаться с http:// или https://.",
  "webhooks.form.eventsRequired": "Выберите хотя бы одно событие: точка, которая ничего не слушает, никогда не вызывается.",
  "webhooks.form.format": "Формат",
  "webhooks.form.format.generic": "Generic (JSON kconmon-ng)",
  "webhooks.form.format.slack": "Slack",
  "webhooks.form.format.telegram": "Telegram",
  "webhooks.form.format.alertmanager": "Alertmanager",
  "webhooks.form.formatHint.generic":
    "Собственный JSON kconmon-ng с подписью X-Kconmon-Signature: для приёмника, написанного под контракт доставки.",
  "webhooks.form.formatHint.slack":
    "Входящий вебхук Slack (Mattermost и Rocket.Chat тоже его принимают): одна строка с состоянием, объектом и ссылкой в консоль. " +
    "Slack подпись не проверяет, но секрет всё равно обязателен.",
  "webhooks.form.formatHint.telegram":
    "Бот Telegram: URL вида https://api.telegram.org/bot<token>/sendMessage, а ID чата указывает, куда пишет бот. " +
    "Секрет всё равно обязателен.",
  "webhooks.form.formatHint.alertmanager":
    "Нагрузка вебхука Alertmanager (версия 4), по одному алерту на доставку: для инструментов, которые уже читают вебхуки Alertmanager.",
  "webhooks.form.chatId": "ID чата",
  "webhooks.form.chatIdRequired":
    "Для Telegram нужен ID чата: числовой id (у групп и каналов отрицательный) или @имя_канала.",
  "webhooks.form.chatIdFormat":
    "ID чата: число (у групп и каналов отрицательное) или @username из 4-32 латинских букв, цифр и _.",
  "webhooks.form.save": "Сохранить точку",
  "webhooks.form.createButton": "Создать точку",
  "webhooks.form.discard": "Отменить изменения",
  "webhooks.form.discardConfirm": "Отменить изменения?",
  "webhooks.form.keepEditing": "Продолжить правку",
  "webhooks.form.failed": "Не удалось сохранить точку",
  "webhooks.row.enabled": "включено",
  "webhooks.row.disabled": "выключено",
  "webhooks.row.signed": "подписывается",
  "webhooks.row.noSecret": "нет секрета",
  "webhooks.row.test": "Тестовая доставка в {name}",
  "webhooks.row.edit": "Изменить {name}",
  "webhooks.row.delete": "Удалить {name}",
  "webhooks.row.confirmDelete": "Подтвердить удаление {name}",
  "webhooks.row.test.verb": "Тест",
  "webhooks.row.edit.verb": "Изменить",
  "webhooks.row.delete.verb": "Удалить",
  "webhooks.row.confirmDelete.verb": "Подтвердить удаление",
  "webhooks.row.neverDelivered": "доставок ещё не было",
  "webhooks.row.queued": "Тест в очереди, исход появится в этой строке.",
  "webhooks.row.deleteFailed": "Не удалось удалить точку",
  "webhooks.row.testFailed": "Не удалось поставить тестовую доставку в очередь",
  "webhooks.row.failures": "{count} {word} подряд",
  /* «сбой», not «отказ». The endpoint is not refusing anything — the delivery
     FAILED, which is the one English word the whole console renders as «сбой»
     (dict/matrix.ts's legend, dict/cards.ts's tier badge, dict/topology.ts's
     health). «отказ» is reserved for a refusal, and a webhook that 500s is not
     one. lib/i18n/index.test.tsx sweeps every dictionary for a relapse. */
  "count.failures.one": "сбой",
  "count.failures.few": "сбоя",
  "count.failures.many": "сбоев",

  "tokens.heading": "Токены API",
  "tokens.listAria": "Токены API",
  "tokens.subject": "Токены",
  "tokens.blurb":
    "Bearer-токены для обращений к этому API без сессии. Консоль хранит хеш, а не сам токен, поэтому секрет " +
    "показывается один раз при создании и потом его уже не достать: потерянный не читают, а выпускают заново.",
  "tokens.empty": "Токенов нет. С токеном к этому API никто не ходит.",
  "tokens.empty.body":
    "Каждый выпущенный токен появится здесь с владельцем, временем последнего использования и сроком действия.",
  "tokens.unavailable": "Токены API недоступны",
  "tokens.new": "Новый токен",
  "tokens.form.create": "Новый токен",
  "tokens.form.name": "Имя",
  "tokens.form.nameHelp": "Для чего этот токен. Именно имя видно в списке и в журнале аудита, а не секрет.",
  "tokens.role":
    "Токен действует с ролью консоли по умолчанию (console.auth.defaultRole), а не с вашей. Если она не задана, " +
    "любой маршрут, которому нужно разрешение, ответит токену 403.",
  "tokens.form.expires": "Истекает",
  "tokens.form.expiresHelp": "Необязательно. Если оставить пустым, токен живёт до отзыва.",
  "tokens.form.expiresNotSet": "Без срока",
  "tokens.form.expiresClear": "Очистить",
  "tokens.form.expiresClearAria": "Очистить срок действия",
  "tokens.form.pastExpiry": "Срок должен быть в будущем: уже истёкший токен не сможет пройти аутентификацию.",
  "tokens.form.nameRequired": "Токену нужно имя: больше списку показать нечего.",
  "tokens.form.badExpiry": "Такую дату истечения страница прочитать не может.",
  "tokens.form.createButton": "Создать токен",
  "tokens.form.failed": "Не удалось создать токен",
  "tokens.secret.title": "Скопируйте {name} сейчас, второй раз секрет не покажут.",
  "tokens.secret.aria": "Секрет нового токена",
  "tokens.secret.copy": "Скопировать токен",
  "tokens.secret.copied": "Токен скопирован.",
  "tokens.secret.noClipboard": "Браузер не дал странице доступ к буферу обмена. Выделите токен выше и скопируйте.",
  "tokens.secret.refused": "Браузер отказал в копировании. Выделите токен выше и скопируйте.",
  "tokens.secret.dismiss": "Я сохранил",
  "tokens.head.name": "Имя",
  "tokens.head.owner": "Владелец",
  "tokens.head.created": "Создан",
  "tokens.head.lastUsed": "Последнее использование",
  "tokens.head.expires": "Истекает",
  "tokens.head.state": "Состояние",
  "tokens.head.actions": "Действия",
  "tokens.lastUsed.never": "не использовался",
  "tokens.expires.none": "без срока",
  "tokens.state.active": "действует",
  "tokens.revoked": "отозван",
  "tokens.expired": "истёк",
  "tokens.row.delete": "Отозвать {name}",
  "tokens.row.confirmDelete": "Подтвердить отзыв {name}",
  "tokens.row.deleteFailed": "Не удалось отозвать токен",
  "tokens.row.purge": "Удалить {name}",
  "tokens.row.confirmPurge": "Подтвердить удаление {name}",
  "tokens.row.purgeFailed": "Не удалось удалить токен",
  "tokens.row.delete.verb": "Отозвать",
  "tokens.row.confirmDelete.verb": "Подтвердить отзыв",
  "tokens.row.purge.verb": "Удалить",
  "tokens.row.confirmPurge.verb": "Подтвердить удаление",
  "tokens.row.purgeHint": "Этот токен больше ничего не аутентифицирует. Удаление убирает строку насовсем.",

  "link.investigate": "Инциденты",
  "link.explore": "Метрики",
  "link.alerting": "Оповещения",

  "bundle.heading": "Экспорт и импорт конфигурации",
  "bundle.blurb":
    "Цели, определения проверок, расписания, правила оповещений, точки вебхуков и окна работ. Только объявленное, " +
    "ничего из наблюдённого. С правом rbac:manage пакет несёт ещё и пользовательские РОЛИ (привязки экспортируются " +
    "для истории и никогда не импортируются: привязка называет человека в пространстве имён исходной консоли). " +
    "Каждый раздел применяется, только если у вас есть право, которого требует его собственная страница. Точки " +
    "вебхуков импорт НЕ создаёт: секрет в пакет не кладётся, а без секрета точки не существует. Сначала создайте " +
    "точку здесь, потом импортируйте — импорт применит url, события и флаг включения.",
  "bundle.export": "Экспортировать конфигурацию",
  "bundle.exportFailed": "Не удалось экспортировать конфигурацию",
  "bundle.exportOmitted":
    "Выгружено без разделов: {sections}. Этой учётной записи они недоступны, а импорт файла оставит их как есть.",
  "bundle.field": "Пакет конфигурации",
  "bundle.choose": "Выбрать пакет…",
  "bundle.noFile": "Файл не выбран",
  "bundle.dryRunNote":
    "Как только файл выбран, идёт пробный прогон. Он ничего не пишет и по каждой коллекции показывает, что сделает " +
    "импорт.",
  "bundle.apply": "Применить импорт",
  "bundle.importRefused": "Импорт отклонён",
  "bundle.notJson": "Файл не разобрался как JSON. Пакет конфигурации выглядит ровно так, как его выгружает эта страница.",
  "bundle.notObject": "JSON корректный, но это не пакет: пакет должен быть объектом JSON.",
  "bundle.versionMismatch":
    "Консоль читает пакеты версии {expected}, а файл объявляет {found}. Затащить только понятную сборке часть " +
    "значило бы выдать частичное восстановление за полное, поэтому импорт отклонён.",
  "bundle.dryRun": "Пробный прогон, ничего не записано.",
  "bundle.applied": "Применено. Записи ниже действительно прошли.",
  "bundle.table.aria": "Итог импорта по коллекциям",
  "bundle.col.collection": "Коллекция",
  "bundle.col.created": "Создано",
  "bundle.col.updated": "Обновлено",
  "bundle.col.unchanged": "Без изменений",
  "bundle.col.skipped": "Пропущено",
  "bundle.errors": "Ошибки",
  "bundle.warnings": "Предупреждения",
  "collection.targets": "Цели",
  "collection.checkDefinitions": "Определения проверок",
  "collection.checkSchedules": "Расписания проверок",
  "collection.alertRules": "Правила оповещений",
  "collection.webhooks": "Вебхуки",
  "collection.maintenanceWindows": "Окна работ",
  "collection.rbacRoles": "Пользовательские роли",
  "collection.rbacBindings": "Привязки ролей",
  "collection.rbac": "Управление доступом",

  "about.heading": "Об этой консоли",
  "about.authMode": "Режим аутентификации",
  "about.roles": "Ваши роли",
  "about.subject": "Ваш субъект",
  "about.version": "Сборка консоли",
  "about.commit": "Коммит",
  "about.controller": "Контроллер",
  "about.prometheus": "Prometheus",
  "about.database": "База данных",
  "about.configured": "настроен",
  "about.notConfigured": "не настроен",
  "about.configured.f": "настроена",
  "about.notConfigured.f": "не настроена",
  "about.links": "Ссылки",
  "about.links.docs": "Документация",
  "about.links.releaseNotes": "Заметки к релизам",
  "about.links.source": "Исходники на GitHub",
  "about.anonymous":
    "Анонимный режим: каждый неаутентифицированный запрос идёт с ролью {role} (console.auth.anonymous.role). " +
    "Входа нет.",
  "about.retention":
    "Хранение: база держит историю {days} дн. (console.database.retentionDays), а очиститель пишет в лог, что " +
    "именно вычистил.",
  "about.retention.off":
    "Хранение: очистка выключена (console.database.retentionDays: 0) — история копится, пока её не удалят руками.",
  "about.maintenance":
    "Окна работ объявляют там, где они что-то объясняют: на {investigate} и {explore}, рядом с графиком, который " +
    "они закрывают. Полный список, включая целиком будущие окна, ведётся на странице {alerting}, рядом с " +
    "сигналами, которые окно глушит. Роли и их привязки из этой консоли не администрируются вообще, а токены " +
    "API — да, в разделе выше.",
});

/**
 * pluralKey picks the form `count` takes IN THE LANGUAGE ON SCREEN. Duplicated
 * per dictionary on purpose — see lib/i18n/README.md's one-file-per-surface
 * rule — and it takes the locale for the same reason dict/annotations.ts's
 * countForm does.
 *
 * It did not, and the doc comment justified that with "English fills all three
 * slots with the same word, so the Russian rule runs there too and changes
 * nothing". That is not true of this table: `count.failures.*` is
 * failure/failures/failures, and the Russian rule sends 21, 31, 101 and 1001 to
 * the ONE form. An English console read «21 failure». English has exactly two
 * forms and only the number 1 takes the singular.
 */
export function pluralKey(
  locale: string,
  count: number,
  one: SettingsKey,
  few: SettingsKey,
  many: SettingsKey,
): SettingsKey {
  if (locale !== "ru") return count === 1 ? one : many;
  const hundred = Math.abs(count) % 100;
  const ten = Math.abs(count) % 10;
  if (hundred >= 11 && hundred <= 14) return many;
  if (ten === 1) return one;
  if (ten >= 2 && ten <= 4) return few;
  return many;
}
