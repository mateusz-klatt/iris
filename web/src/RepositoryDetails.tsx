import { useCallback, useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { getRepositoryAliases, type Repository } from "./api";

type AliasState =
  | { kind: "idle" }
  | { kind: "loading" }
  | { kind: "ready"; aliases: string[] }
  | { kind: "error" };

function isAbort(error: unknown): boolean {
  return error instanceof Error && error.name === "AbortError";
}

/**
 * Technical details (repository ID and aliases) for a project in Fleet.
 * On compact overviews (`repository.aliases === undefined`), aliases are fetched lazily
 * when the `<details>` block is opened (#778) and invalidated when `alias_count` changes.
 */
export function RepositoryDetails({ repository }: { repository: Repository }) {
  const { t } = useTranslation();
  const [state, setState] = useState<AliasState>({ kind: "idle" });
  const detailsRef = useRef<HTMLDetailsElement>(null);
  const controllerRef = useRef<AbortController | null>(null);
  const provided = repository.aliases;
  const hasLazyAliases = provided === undefined && repository.alias_count !== 0;

  const load = useCallback(() => {
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    setState({ kind: "loading" });
    void getRepositoryAliases(repository.id, controller.signal).then(
      (aliases) => {
        if (!controller.signal.aborted) {
          setState({ kind: "ready", aliases });
        }
      },
      (error: unknown) => {
        if (controller.signal.aborted) return;
        setState(isAbort(error) ? { kind: "idle" } : { kind: "error" });
      },
    );
  }, [repository.id]);

  useEffect(() => {
    if (detailsRef.current!.open && hasLazyAliases) {
      load();
    } else {
      setState({ kind: "idle" });
    }
    return () => {
      controllerRef.current?.abort();
    };
  }, [hasLazyAliases, load, repository.alias_count]);

  const aliases = provided ?? (repository.alias_count === 0 ? [] : state.kind === "ready" ? state.aliases : null);

  return (
    <details
      ref={detailsRef}
      className="repository-details"
      onToggle={(event) => {
        if (event.currentTarget.open && aliases === null && state.kind !== "loading") {
          load();
        }
      }}
    >
      <summary>{t("console.aliases")}</summary>
      <code>{repository.id}</code>
      {aliases !== null ? <ul>{aliases.map((alias) => <li key={alias}>{alias}</li>)}</ul> : null}
      {aliases === null && state.kind === "loading" ? <p role="status">{t("console.loadingAliases")}</p> : null}
      {aliases === null && state.kind === "error" ? (
        <div role="alert">
          <p>{t("operator.loadError")}</p>
          <button type="button" className="secondary-button" onClick={load}>{t("operator.retry")}</button>
        </div>
      ) : null}
    </details>
  );
}
