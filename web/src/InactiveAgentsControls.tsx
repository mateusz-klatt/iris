import { useTranslation } from "react-i18next";

export function InactiveAgentsControls({
  loading,
  error,
  hasMore,
  onLoadMore,
  onRetry,
}: {
  loading?: boolean;
  error?: boolean;
  hasMore?: boolean;
  onLoadMore?: () => void;
  onRetry?: () => void;
}) {
  const { t } = useTranslation();
  return (
    <>
      {loading ? <p role="status">{t("console.loadingInactive")}</p> : null}
      {error ? (
        <div role="alert">
          <p>{t("operator.loadError")}</p>
          <button type="button" className="secondary-button" onClick={onRetry}>{t("operator.retry")}</button>
        </div>
      ) : null}
      {hasMore && !loading ? (
        <button type="button" className="secondary-button" onClick={onLoadMore}>{t("console.moreInactive")}</button>
      ) : null}
    </>
  );
}
