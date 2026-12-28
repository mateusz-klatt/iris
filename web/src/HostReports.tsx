import { Fragment, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import type { Agent, DoctorClient, DoctorReport, DoctorReports } from "./api";
import { computerSummaries, doctorStatusKey, isReportStale, systemName } from "./doctorStatus";
import { formatWhen } from "./i18n";

export function HostDoctorCell({ entry }: { entry: { report: DoctorReport; client: DoctorClient } | undefined }) {
  const { t, i18n } = useTranslation();
  if (entry === undefined) {
    return <td data-health="none">{t("operator.noHostReport")}</td>;
  }
  const { report, client } = entry;
  const stale = isReportStale(report);
  const checked = report.checked_at ? formatWhen(report.checked_at, i18n.language) : "";
  return (
    <td
      className="host-doctor-cell"
      data-health={client.status}
      data-stale={stale ? "yes" : "no"}
      title={client.detail || undefined}
    >
      <span>{t(doctorStatusKey(client))}</span>
      {checked ? <small>{t("operator.checkedAt", { date: checked })}</small> : null}
      {stale ? <small className="stale-note">{t("operator.doctorStaleShort")}</small> : null}
    </td>
  );
}

function HostReport({ report, system }: { report: DoctorReport; system?: string }) {
  const { t, i18n } = useTranslation();
  const stale = isReportStale(report);
  const host = report.host === "unknown" ? t("operator.doctorUnknownHost") : report.host;
  const title = system === undefined ? host : `${host} · ${system}`;
  return (
    <section className="host-report" data-host={report.host} data-stale={stale ? "yes" : "no"} aria-label={title}>
      <h2>{title}</h2>
      {report.checked_at !== null ? <p>{t("operator.checkedAt", { date: formatWhen(report.checked_at, i18n.language) })}</p> : null}
      {stale ? <p className="stale-note">{t("operator.doctorStale")}</p> : null}
      <ul className="message-list">
        {report.clients.map((client) => (
          <li key={client.client}>
            <article className="message-row" data-client={client.client} data-status={client.status}>
              <div>
                <strong>{client.client}</strong>
                <small>
                  {t("operator.version")}: {client.version ? client.version : t("operator.none")}
                </small>
              </div>
              <span className="status">{t(doctorStatusKey(client))}</span>
              <p>
                {client.status === "silent" || client.status === "slow" ? <span>{t("operator.cause")}: </span> : null}
                {client.detail}
              </p>
            </article>
          </li>
        ))}
      </ul>
    </section>
  );
}

/** The whole reports. On a computer with more than one, each names the system that it is about. */
export function HostReports({ reports }: { reports: DoctorReport[] }) {
  const { t } = useTranslation();
  return reports.map((report) => {
    const shared = reports.some((other) => other !== report && other.host === report.host);
    return <HostReport key={`${report.host}/${report.platform}`} report={report} system={shared ? systemName(report, t) : undefined} />;
  });
}

// What a cell says about each report of a computer, under the name of its system if there are several.
function PerSystem({ reports, children }: { reports: DoctorReport[]; children: (report: DoctorReport) => ReactNode }) {
  const { t } = useTranslation();
  if (reports.length === 1) {
    return reports.map(children);
  }
  return reports.map((report) => (
    <div key={systemName(report, t)} className="computer-system">
      <strong>{systemName(report, t)}</strong>
      {children(report)}
    </div>
  ));
}

// Clients of one status share a line, in the report's order, so a computer stays one short row.
function ClientStatuses({ clients }: { clients: DoctorClient[] }) {
  const { t } = useTranslation();
  const byStatus = new Map<ReturnType<typeof doctorStatusKey>, string[]>();
  for (const client of clients) {
    const key = doctorStatusKey(client);
    byStatus.set(key, [...(byStatus.get(key) ?? []), client.client]);
  }
  return [...byStatus].map(([key, names], index) => <Fragment key={key}>{index > 0 ? <br /> : null}{t(key)}: {names.join(", ")}</Fragment>);
}

/** One row for each computer, above the whole reports. */
export function ComputerSummaryTable({ doctor, agents }: { doctor: DoctorReports | null; agents: Agent[] }) {
  const { t, i18n } = useTranslation();
  const computers = computerSummaries(doctor, agents);
  if (computers.length === 0) return null;
  return (
    <table className="stack-table computer-summary">
      <caption className="sr-only">{t("operator.doctorComputer")}</caption>
      <thead>
        <tr>
          <th scope="col">{t("operator.doctorComputer")}</th>
          <th scope="col">{t("operator.doctorLastSeen")}</th>
          <th scope="col">{t("operator.doctorLastReport")}</th>
          <th scope="col">{t("operator.doctorTitle")}</th>
        </tr>
      </thead>
      <tbody>
        {computers.map(({ host, lastSeen, reports }) => (
          <tr key={host}>
            <th scope="row">{host === "unknown" ? t("operator.doctorUnknownHost") : host}</th>
            <td data-label={t("operator.doctorLastSeen")}>{lastSeen === null ? t("operator.noActivity") : formatWhen(lastSeen, i18n.language)}</td>
            <td data-label={t("operator.doctorLastReport")}>
              {reports.length === 0 ? t("operator.noHostReport") : <PerSystem reports={reports}>{(report) => (
                report.checked_at === null || Number.isNaN(Date.parse(report.checked_at)) ? <strong className="computer-stale">{t("operator.doctorDateUnknown")}</strong>
                  : <><span>{formatWhen(report.checked_at, i18n.language)}</span>{isReportStale(report) ? <strong className="computer-stale">{t("operator.doctorStaleShort")}</strong> : null}</>
              )}</PerSystem>}
            </td>
            <td>{reports.length === 0 ? "–" : <PerSystem reports={reports}>{(report) => <ClientStatuses clients={report.clients} />}</PerSystem>}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}
