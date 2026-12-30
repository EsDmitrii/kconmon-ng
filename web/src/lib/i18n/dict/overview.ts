import { defineDict, type Dictionary } from "@/lib/i18n";

/**
 * overview — pages/overview.tsx: the three stat tiles, the worst-pairs table
 * and the three summary panels (firing alerts, open incidents, recent events).
 *
 * NOT HERE, on purpose:
 *   - `problem.detail` behind every "unavailable" note. The card prints
 *     `error.message`, which IS the server's own sentence (ApiError carries
 *     problem+json through verbatim), and the only strings below are the
 *     headline WE put above it.
 *   - node names, pair names, incident titles, alert names, alert label sets,
 *     event summaries and event scopes. All data.
 *   - a raw severity this console does not know ("no severity" is our word for
 *     an EMPTY one; anything else Prometheus labelled is printed as it came).
 *   - permission strings (incidents:read, events:read, alerts:read) and config
 *     keys (database.dsnFile, console.prometheus.address) — an operator
 *     types those into a role binding or a values file.
 *   - "#", "→" and "—". Symbols, not prose; identical in both languages.
 *
 * The Live feed's severity words are duplicated here rather than shared (QA
 * round 1, finding #14 keeps the two surfaces saying ONE word per severity —
 * that is a wording rule, not a reason to make two pages share a file).
 */

const en = {
  "title": "Overview",
  "description": "Cluster health at a glance, recomputed from Prometheus every 15s.",
  /* Engaged, every query on this page has its poll off — promising a 15s
     refresh would describe a page that is deliberately frozen. */
  "description.engaged": "Cluster health at the instant you are viewing. Nothing here refreshes.",
  /* The "?" by the title (M7-5); the docs page is docs/console/overview. */
  "help.body":
    "The landing page: is the fleet healthy right now, and if not, which pairs are the problem? " +
    "The health statement leads, computed from the pair matrix across all four probes, TCP, UDP, ICMP and path MTU, on the pod plane; trouble names the protocol it is on. " +
    "The stat tiles and the worst-pairs table below show one protocol at a time: pick it with the TCP/UDP/ICMP/PMTU selector. " +
    "Live, the page recomputes from Prometheus every 15s; with the Time Machine engaged, nothing refreshes.",

  "loading": "Loading overview…",
  /* The three summary panels share one skeleton and one sr-only line. */
  "panel.loading": "Loading…",

  /* The qualifier every pair number below the header needs: one protocol, one
     plane — and since P3 the protocol follows the selector, so it arrives as a
     parameter. Protocol names and "pod" are identifiers; only "plane" is ours. */
  "qualifier": "{protocol} · pod plane",
  /* The header chip: the statement beside it reads all four protocols. */
  "qualifier.crossPlane": "TCP/UDP/ICMP/PMTU · pod plane",
  /* The selector over the tiles — the matrix page's own word for it. */
  "protocol.aria": "Protocol",

  /* ── the failed-dependency card ─────────────────────────────────────────── */
  "problem.matrix": "The pair matrix is unavailable",
  "problem.topology": "The node list is unavailable",
  "problem.retry":
    "The page keeps retrying every 15s. If it persists, check that the console can reach Prometheus.",
  /* The one case where the server's own sentence is NOT what gets printed:
     nothing readable arrived, so the fetch layer's or the JSON parser's own
     wording would be standing in for it — a mechanism nobody can act on, in one
     language whatever the chrome is set to. */
  "problem.unreadable":
    "The console could not read the answer. Something between the browser and the console — an ingress, a proxy, a dropped connection — replied instead of it.",

  /* ── stat tiles ─────────────────────────────────────────────────────────── */
  "tiles.nodesReady": "Nodes ready",
  "tiles.nodesReady.noTopology": "Topology unavailable",
  /* The topology ANSWERED and carried no nodes at all, while agents (or the
     matrix) plainly know of some. "0/0" would be this page inventing an empty
     cluster, so the tile counts what it actually has and names the source —
     readiness is the half nobody told it. */
  "tiles.nodesReady.fromAgents": "Counted from agents — no k8s node inventory, so readiness is unknown.",
  "tiles.nodesReady.fromMatrix": "Counted from the pair matrix — no k8s node inventory, so readiness is unknown.",
  /* A historical fold is bounded by what the event log kept, and the body says
     so in its own counters. Shown only when a bound actually bit. */
  "tiles.nodesReady.bounded.truncated": "The event window was truncated, so this reconstruction is partial.",
  "tiles.nodesReady.bounded.unfoldable": "{count} events carried no node detail and could not be folded in.",
  /* Bare-host agents (kconmon-ng.io/external: "true") beside the tile's count.
     The count itself is Kubernetes readiness, which an external host has none
     of, so the arithmetic stays put and this hint says how many sit outside it. */
  "tiles.nodesReady.external.one": "+{count} external agent",
  "tiles.nodesReady.external.many": "+{count} external agents",
  "tiles.failing": "Failing pairs",
  "tiles.failing.tone": "Fail ≥ 10%",
  "tiles.degraded": "Degraded pairs",
  "tiles.degraded.tone": "Fail 1–10%",
  "tiles.degraded.tone.pmtu": "Reduced or recovering path",
  "tiles.failing.tone.pmtu": "Black hole",
  /* Zero over zero. A bare "0" under "Failing pairs" reads as a clean fleet,
     and the nodes tile beside it already answers "nothing measured" with an
     em-dash — the pair tiles now say it the same way. */
  "tiles.pairs.noData": "No pair was measured here, so there is nothing to count.",

  /* ── the health statement (M4-6) ────────────────────────────────────────── */
  /* The page's lead: the summarize() verdict in words. It only speaks when at
     least one pair is scored — a health claim needs evidence — and the healthy
     claim shrinks to the scored set when the scored/measured gap exists. */
  "health.failing.one": "{count} pair failing",
  "health.failing.many": "{count} pairs failing",
  "health.degraded.one": "{count} pair degraded",
  "health.degraded.many": "{count} pairs degraded",
  "health.healthy.one": "The one measured pair is healthy",
  "health.healthy.many": "All {count} pairs healthy",
  "health.healthy.scoped": "All {count} scored pairs healthy",
  /* The cross-plane lead (P3): the tiles follow the selector, but the header
     reads every protocol and names the worst one when there is trouble. The
     count is that plane's OWN — never a sum across planes. TCP/UDP/ICMP are
     identifiers, identical in both languages. */
  "health.failing.one.plane": "{count} pair failing ({plane})",
  "health.failing.many.plane": "{count} pairs failing ({plane})",
  "health.degraded.one.plane": "{count} pair degraded ({plane})",
  "health.degraded.many.plane": "{count} pairs degraded ({plane})",

  /* ── first-run setup progress (M4-6) ────────────────────────────────────── */
  /* One card for the install path, replacing the noData slate while Live shows
     zero measured pairs. Step values are data (a count, yes/no); the fix lines
     under unmet steps name the next thing to check. */
  "setup.title": "Setup progress",
  "setup.agents": "Agents registered",
  "setup.agents.fix": "No agent has registered with the controller yet — check that the agent DaemonSet is running.",
  "setup.prometheus": "Prometheus scraped",
  "setup.prometheus.fix":
    "Prometheus answered with no agent series yet — check that it scrapes the agents (ServiceMonitor or scrape_config).",
  "setup.probes": "First probe round",
  "setup.yes": "yes",
  "setup.no": "not yet",
  "setup.waiting": "waiting",

  /* ── worst pairs ────────────────────────────────────────────────────────── */
  "worstPairs.title": "Worst pairs",
  /* English needs two forms, Russian sidesteps the count entirely ("Измерено
     пар: 5" agrees with nothing) — so both keys carry the same ru string. */
  "worstPairs.measured.one": "{count} measured pair",
  "worstPairs.measured.many": "{count} measured pairs",

  /* The scored/measured gap, stated wherever it exists rather than only at
     scored=0: 9 ranked out of 90 measured is not a healthy fleet, it is a
     mostly unranked one. */
  "worstPairs.scoredGap": "{scored} of {total} pairs have a failure ratio; the rest have no failure samples.",

  "worstPairs.empty.noData.title": "No probe data in Prometheus yet",
  "worstPairs.empty.noData.body":
    "Pairs appear here once the agents have completed a probe round and Prometheus has scraped them — usually within a minute of the DaemonSet becoming ready.",
  /* Engaged, "not yet" is the wrong tense: the DaemonSet's first round is not
     something a past instant is still waiting for. */
  "worstPairs.empty.noData.title.engaged": "No probe data at this instant",
  "worstPairs.empty.noData.body.engaged":
    "Prometheus has no samples for these pairs at the instant you are viewing. Return to Live, or pick another instant.",
  "worstPairs.empty.unscored.title": "No failure ratio for these pairs",
  "worstPairs.empty.unscored.body.one":
    "{count} pair is reporting latency, but the failure-ratio series has no samples here — worst-first ranking needs it, so this list stays empty rather than reading as healthy.",
  "worstPairs.empty.unscored.body.many":
    "{count} pairs are reporting latency, but the failure-ratio series has no samples here — worst-first ranking needs it, so this list stays empty rather than reading as healthy.",
  "worstPairs.empty.healthy.title": "No failing or degraded pairs",
  "worstPairs.empty.healthy.body":
    "Every scored pair is under a 1% failure ratio. Anything that crosses that line shows up here, worst first.",
  "worstPairs.empty.healthy.body.pmtu":
    "Every measured path carries full-size datagrams. A reduced path or a black hole shows up here, worst first.",
  /* The healthy slate's next step: the whole matrix, in the same "open X"
     shape the alerts and events panels use. */
  "worstPairs.open": "open Matrix",

  "table.caption": "Worst pairs by failure ratio or packet loss",
  "table.pair": "Pair",
  /* The worst of the two ratios, the same figure the matrix colours a cell by. */
  "table.fail": "Fail / loss %",
  "table.rtt": "p95 RTT",
  "table.pathMtu": "Path MTU / probe",
  "table.status": "Status",
  "table.status.failing": "Failing",
  "table.status.degraded": "Degraded",
  /* The row's investigate affordance — deliberately the same word the firing-alert rows use. */
  "table.investigate": "investigate",
  /* The neutral badge after an external agent's name in a pair: identity, not a
     status, and the same word the topology map and the node card wear
     (lib/i18n/cards.test.tsx pins the equality). */
  "table.external": "external",

  /* ── firing alerts ──────────────────────────────────────────────────────── */
  "alerts.title": "Firing alerts",
  "alerts.open": "open Alerting",
  "alerts.engaged": "Alert state is a live-only signal — Prometheus keeps no firing history here.",
  "alerts.denied": "Firing alerts need alerts:read. Ask an administrator for access.",
  "alerts.error": "The firing set is unavailable right now.",
  "alerts.noPrometheus":
    "Prometheus is not configured for this console — set console.prometheus.address. There is no firing state to show.",
  /* NOT "nothing is firing": this card reads the rules this console manages and
     no others, so a quiet list is a fact about OUR rules, never about the
     cluster. Somebody else's rule may well be firing this second. */
  "alerts.empty": "None of this console's rules is firing. Rules are managed on Alerting; Prometheus evaluates them.",
  "alerts.hidden.one": "{count} more firing alert is not shown here.",
  "alerts.hidden.many": "{count} more firing alerts are not shown here.",
  /* `severity` is the Prometheus LABEL name, so it stays in both languages —
     this is the badge for a row that carries the label empty. */
  "alerts.noSeverity": "no severity",
  /* The card's own bound. kconmon-ng is not an aggregator of everybody's alerts:
     a rule this console does not manage belongs to whoever wrote it, and its
     firing state is read in Alertmanager and Grafana, not here. */
  "alerts.managedOnly":
    "This card lists only the rules this console manages. Anything else firing in this cluster is read in " +
    "Alertmanager or Grafana, not here.",
  "alerts.investigate": "investigate",

  /* ── open incidents ─────────────────────────────────────────────────────── */
  "incidents.title": "Open incidents",
  "incidents.denied": "Open incidents need incidents:read. Ask an administrator for access.",
  "incidents.error": "The incident list is unavailable right now.",
  "incidents.empty": "No open incidents. Saving an investigation on Incidents opens one.",
  /* The empty slate's next step — the page the sentence above names. */
  "incidents.open": "open Incidents",
  /* Our word for an incident whose scope is EMPTY; any other scope is data. */
  "incidents.scope.global": "global",
  /* Engaged, scanIncidents hit its page cap before the list ended (`truncated`). */
  "incidents.scanCapped": "The scan stopped at its page limit, so an older incident open at this instant may be missing.",

  /* ── recent events ──────────────────────────────────────────────────────── */
  "events.title": "Recent events",
  "events.open": "open Events",
  "events.denied": "Fleet events need events:read. Ask an administrator for access.",
  "events.error": "The event feed is unavailable right now.",
  "events.empty":
    "Nothing has happened yet. Agent restarts, node readiness changes and MTR triggers land here.",
  /* Engaged the panel asks for the newest ten AT OR BEFORE t, so an empty
     answer means "nothing by then", not "nothing ever". */
  "events.empty.engaged":
    "No events at or before the instant you are viewing. Return to Live, or pick another instant.",

  "severity.info": "Info",
  "severity.warn": "Warn",
  "severity.error": "Error",

  /* The age column, coarse on purpose (see fmtAge). Units only — the letters
     are the same ones dict/alerting.ts's "{count} с назад" family uses, so one
     age reads the same on both surfaces. */
  "age.seconds": "{count}s",
  "age.minutes": "{count}m",
  "age.hours": "{count}h",
  "age.days": "{count}d",

  /* Said once, by both the incidents and the events panel. */
  "db.note": "History needs a database — set database.dsnFile (Helm: database.existingSecret). Nothing was requested.",
  /* A failed GET /api/v1/config, told apart from a console with no database (useDatabaseAvailable's
     `error`): the gate line above would send the operator to set a key that may well be set. */
  "config.failed": "Could not read the console configuration, so nothing was requested: {error}",
  "config.failed.generic": "the request failed",
} as const;

export type OverviewKey = keyof typeof en;

/**
 * «Сбой» is this console's word for failing, «деградация» for degraded, and
 * they hold across the tiles, the table badge and the blank slates — the same
 * one-word-per-concept rule the matrix and topology legends follow.
 *
 * "Warn" is «Внимание» rather than «Предупреждение»: the badge sits in a fixed
 * 5.25rem column on /live and the long word does not fit it, so the short one
 * wins on both pages rather than the vocabulary splitting between them.
 */
export const overviewDict: Dictionary<OverviewKey> = defineDict(en, {
  "title": "Обзор",
  "description": "Здоровье кластера одним взглядом, пересчёт из Prometheus каждые 15 с.",
  "description.engaged": "Здоровье кластера на выбранный момент, без обновления.",
  "help.body":
    "Стартовая страница: здоров ли флот прямо сейчас, а если нет — какие пары виноваты. " +
    "Сверху вердикт о здоровье словами, посчитанный по матрице пар по всем четырём пробам: TCP, UDP, ICMP и MTU пути, на плоскости pod; проблема называет свой протокол. " +
    "Плитки сводки и таблица худших пар ниже показывают один протокол за раз, выбирается он переключателем TCP/UDP/ICMP/PMTU. " +
    "Вживую страница пересчитывается из Prometheus каждые 15 с; с включённой Машиной времени ничего не обновляется.",

  "loading": "Загрузка обзора…",
  "panel.loading": "Загрузка…",

  "qualifier": "{protocol} · плоскость pod",
  "qualifier.crossPlane": "TCP/UDP/ICMP/PMTU · плоскость pod",
  "protocol.aria": "Протокол",

  "problem.matrix": "Матрица пар недоступна",
  "problem.topology": "Список узлов недоступен",
  "problem.retry":
    "Страница повторяет запрос каждые 15 с. Если не отпускает, проверьте, дотягивается ли консоль до Prometheus.",
  "problem.unreadable":
    "Консоль не смогла прочитать ответ. Похоже, ответила не она, а что-то по дороге: ingress, прокси или оборвавшееся соединение.",

  "tiles.nodesReady": "Готовых узлов",
  "tiles.nodesReady.noTopology": "Топология недоступна",
  "tiles.nodesReady.fromAgents": "Считано по агентам, без инвентаря узлов k8s: готовность неизвестна.",
  "tiles.nodesReady.fromMatrix": "Считано по матрице пар, без инвентаря узлов k8s: готовность неизвестна.",
  "tiles.nodesReady.bounded.truncated": "Окно событий обрезано, поэтому восстановление неполное.",
  "tiles.nodesReady.bounded.unfoldable": "Событий без деталей узла, которые не свернулись: {count}.",
  /* Both forms carry one string: «внешних агентов: N» agrees with every count,
     where «+2 внешних агентов» would not (README: sidestep the plural). */
  "tiles.nodesReady.external.one": "Ещё внешних агентов: {count}",
  "tiles.nodesReady.external.many": "Ещё внешних агентов: {count}",
  "tiles.failing": "Пары со сбоями",
  "tiles.failing.tone": "Сбой ≥ 10%",
  "tiles.degraded": "Пары с деградацией",
  "tiles.degraded.tone": "Сбой 1–10%",
  "tiles.degraded.tone.pmtu": "Путь сужен или после сбоя",
  "tiles.failing.tone.pmtu": "Чёрная дыра",
  "tiles.pairs.noData": "Здесь не измерена ни одна пара, считать нечего.",

  "health.failing.one": "Пар со сбоями: {count}",
  "health.failing.many": "Пар со сбоями: {count}",
  "health.degraded.one": "Пар с деградацией: {count}",
  "health.degraded.many": "Пар с деградацией: {count}",
  "health.healthy.one": "Единственная измеренная пара здорова",
  "health.healthy.many": "Все измеренные пары здоровы: {count}",
  "health.healthy.scoped": "Все оценённые пары здоровы: {count}",
  "health.failing.one.plane": "Пар со сбоями: {count} ({plane})",
  "health.failing.many.plane": "Пар со сбоями: {count} ({plane})",
  "health.degraded.one.plane": "Пар с деградацией: {count} ({plane})",
  "health.degraded.many.plane": "Пар с деградацией: {count} ({plane})",

  "setup.title": "Ход установки",
  "setup.agents": "Агентов зарегистрировано",
  "setup.agents.fix": "Ни один агент ещё не зарегистрировался у контроллера — проверьте, что DaemonSet агентов запущен.",
  "setup.prometheus": "Prometheus собрал метрики",
  "setup.prometheus.fix":
    "У Prometheus пока нет серий агентов — проверьте, что он собирает их метрики (ServiceMonitor или scrape_config).",
  "setup.probes": "Первый круг зондирования",
  "setup.yes": "да",
  "setup.no": "пока нет",
  "setup.waiting": "ожидание",

  "worstPairs.title": "Худшие пары",
  "worstPairs.measured.one": "Измерено пар: {count}",
  "worstPairs.measured.many": "Измерено пар: {count}",

  "worstPairs.scoredGap": "Оценку имеют {scored} из {total} пар, у остальных нет выборок сбоев.",

  "worstPairs.empty.noData.title": "В Prometheus ещё нет данных зондов",
  "worstPairs.empty.noData.body":
    "Пары появятся, как только агенты пройдут круг зондирования, а Prometheus их соберёт. Обычно это минута с того момента, как DaemonSet стал готов.",
  "worstPairs.empty.noData.title.engaged": "На этот момент данных зондов нет",
  "worstPairs.empty.noData.body.engaged":
    "У Prometheus нет выборок по этим парам на просматриваемый момент. Вернитесь в реальное время или выберите другой момент.",
  "worstPairs.empty.unscored.title": "Для этих пар нет доли сбоев",
  "worstPairs.empty.unscored.body.one":
    "Пар с измеренной задержкой: {count}, но у серии доли сбоев здесь нет ни одной выборки. Ранжирование от худших держится именно на ней, поэтому список остаётся пустым, а не выдаёт себя за норму.",
  "worstPairs.empty.unscored.body.many":
    "Пар с измеренной задержкой: {count}, но у серии доли сбоев здесь нет ни одной выборки. Ранжирование от худших держится именно на ней, поэтому список остаётся пустым, а не выдаёт себя за норму.",
  "worstPairs.open": "открыть Матрицу",
  "worstPairs.empty.healthy.title": "Пар со сбоями и деградацией нет",
  "worstPairs.empty.healthy.body":
    "У всех оценённых пар доля сбоев ниже 1%. Что перевалит за эту черту, появится здесь, худшее первым.",
  "worstPairs.empty.healthy.body.pmtu":
    "Все измеренные пути пропускают датаграммы полного размера. Суженный путь или чёрная дыра появятся здесь, худшие первыми.",

  "table.caption": "Худшие пары по доле сбоев или потерям пакетов",
  "table.pair": "Пара",
  "table.fail": "Сбой / потери %",
  "table.rtt": "p95 RTT",
  "table.pathMtu": "MTU пути / проба",
  "table.status": "Статус",
  "table.status.failing": "Сбой",
  "table.status.degraded": "Деградация",
  "table.investigate": "расследовать",
  "table.external": "внешний",

  "alerts.title": "Активные оповещения",
  "alerts.open": "открыть Оповещения",
  "alerts.engaged":
    "Состояние оповещений говорит только про сейчас: истории срабатываний Prometheus здесь не держит.",
  "alerts.denied": "Для просмотра активных оповещений нужно право alerts:read. Без него запрос не отправлялся.",
  "alerts.error": "Набор активных оповещений сейчас недоступен.",
  "alerts.noPrometheus":
    "Prometheus для этой консоли не настроен, задайте console.prometheus.address. Пока что состояние срабатываний брать неоткуда.",
  "alerts.empty": "Ни одно правило этой консоли не срабатывает. Правила задаются на странице «Оповещения», вычисляет их Prometheus.",
  "alerts.hidden.one": "Ещё активных оповещений не показано: {count}.",
  "alerts.hidden.many": "Ещё активных оповещений не показано: {count}.",
  "alerts.noSeverity": "без severity",
  "alerts.managedOnly":
    "В карточке только правила, которыми управляет эта консоль. Всё остальное, что горит в кластере, смотрят в " +
    "Alertmanager или Grafana, а не здесь.",
  "alerts.investigate": "расследовать",

  "incidents.title": "Открытые инциденты",
  "incidents.denied": "Для просмотра открытых инцидентов нужно право incidents:read. Без него запрос не отправлялся.",
  "incidents.error": "Список инцидентов сейчас недоступен.",
  "incidents.empty": "Открытых инцидентов нет. Сохраните расследование на странице «Инциденты», и инцидент откроется.",
  "incidents.open": "открыть Инциденты",
  "incidents.scope.global": "глобальный",
  "incidents.scanCapped": "Просмотр остановился на пределе страниц, поэтому более старый инцидент, открытый в этот момент, может отсутствовать в списке.",

  "events.title": "Последние события",
  "events.open": "открыть События",
  "events.denied": "Для просмотра событий кластера нужно право events:read. Без него запрос не отправлялся.",
  "events.error": "Лента событий сейчас недоступна.",
  "events.empty":
    "Пока ничего не происходило. Рестарты агентов, смена готовности узлов и запуски MTR попадают сюда.",
  "events.empty.engaged":
    "На просматриваемый момент и раньше событий нет. Вернитесь в реальное время или выберите другой момент.",

  "severity.info": "Инфо",
  "severity.warn": "Внимание",
  "severity.error": "Ошибка",

  "age.seconds": "{count} с",
  "age.minutes": "{count} м",
  "age.hours": "{count} ч",
  "age.days": "{count} д",

  "db.note": "Истории нужна база, задайте database.dsnFile (Helm: database.existingSecret). Запрос не отправлялся.",
  "config.failed": "Не удалось прочитать конфигурацию консоли, поэтому запрос не отправлялся: {error}",
  "config.failed.generic": "запрос не выполнен",
});
