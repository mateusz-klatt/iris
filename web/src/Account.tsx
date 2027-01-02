// Adapted from the owner's UI export: account forms and feedback, ADR 014 inventory.
import { useState, type FormEvent } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "./api";
import { changePassword, getSession, updateProfile, validNewPassword, type AccountSession } from "./accountApi";
import Assistants from "./Assistants";
import Computers from "./Computers";
import { localeMetadata, supportedLocales } from "./i18n";
import OwnNotes from "./OwnNotes";
import "./account.css";

interface AccountProps {
  session: AccountSession;
  onSession: (session: AccountSession) => void;
  onSignedOut: (passwordChanged?: boolean, kept?: { assistants?: boolean; computers?: boolean }) => void;
}

export default function Account({ session, onSession, onSignedOut }: AccountProps) {
  const { t } = useTranslation();
  const account = session.account;
  const [displayName, setDisplayName] = useState(account.display_name);
  const [storedName, setStoredName] = useState(account.display_name);
  // The header can refresh the session while this page is open. Saving the old name against
  // the new revision would then undo a rename made elsewhere.
  if (storedName !== account.display_name) {
    setStoredName(account.display_name);
    setDisplayName(account.display_name);
  }
  const [profileStatus, setProfileStatus] = useState("");
  const [profileEdit, setProfileEdit] = useState<"display" | "interface" | "correspondence">("display");
  const [profileSaving, setProfileSaving] = useState(false);
  const [currentPassword, setCurrentPassword] = useState("");
  const [newPassword, setNewPassword] = useState("");
  const [confirmation, setConfirmation] = useState("");
  const [passwordStatus, setPasswordStatus] = useState("");
  const [passwordSaving, setPasswordSaving] = useState(false);
  const [hasOwnAssistants, setHasOwnAssistants] = useState(false);
  const [hasOwnComputers, setHasOwnComputers] = useState(false);

  const saveProfile = async (locale: string, edit: "display" | "interface" | "correspondence" = "display", correspondenceLocale = account.correspondence_locale) => {
    const requestedName = edit === "display" ? displayName : account.display_name;
    if (Array.from(requestedName).length > 128) {
      setProfileEdit("display");
      setProfileStatus("accountUi.displayNameInvalid");
      return;
    }
    const profileError = edit === "correspondence" ? "account.correspondenceError" : "account.displayNameError";
    setProfileEdit(edit);
    setProfileSaving(true);
    setProfileStatus("");
    try {
      const updated = await updateProfile(account, requestedName, locale, correspondenceLocale);
      if (updated.id !== account.id) {
        onSignedOut();
        return;
      }
      onSession({ ...session, account: updated });
      setProfileStatus(edit === "display" ? "account.displayNameSaved" : edit === "correspondence" ? "account.correspondenceSaved" : "localeStatus.saved");
    } catch (failure) {
      if (failure instanceof ApiError && failure.status === 401) {
        onSignedOut();
      } else if (failure instanceof ApiError && failure.status === 409) {
        try {
          const latest = await getSession(undefined, session);
          onSession(latest);
          setDisplayName(latest.account.display_name);
          setProfileStatus("account.displayNameConflict");
        } catch (refreshFailure) {
          if (refreshFailure instanceof ApiError && refreshFailure.status === 401) {
            onSignedOut();
          } else {
            setProfileStatus(profileError);
          }
        }
      } else if (failure instanceof ApiError && failure.field === "display_name") {
        setProfileStatus("accountUi.displayNameRefused");
      } else {
        setProfileStatus(profileError);
      }
    } finally {
      setProfileSaving(false);
    }
  };

  const savePassword = async (event: FormEvent) => {
    event.preventDefault();
    if (newPassword !== confirmation) {
      setPasswordStatus("account.passMismatch");
      return;
    }
    if (!validNewPassword(newPassword)) {
      setPasswordStatus("accountUi.passInvalid");
      return;
    }
    if (new TextEncoder().encode(currentPassword).byteLength > 1024) {
      setPasswordStatus("account.passError");
      return;
    }
    setPasswordSaving(true);
    setPasswordStatus("");
    try {
      await changePassword(currentPassword, newPassword);
      setCurrentPassword("");
      setNewPassword("");
      setConfirmation("");
      onSignedOut(true, { assistants: hasOwnAssistants, computers: hasOwnComputers });
    } catch (failure) {
      if (failure instanceof ApiError && failure.status === 401) {
        try {
          await getSession(undefined, session);
          setPasswordStatus("account.passError");
        } catch {
          onSignedOut();
        }
      } else {
        setPasswordStatus(failure instanceof ApiError && failure.status === 429
          ? "account.passRateLimit" : "account.passError");
      }
    } finally {
      setPasswordSaving(false);
    }
  };

  return <section aria-labelledby="iris-account-heading">
    <div className="page-heading"><div>
      <p className="eyebrow">{t("account.eyebrow")}</p>
      <h1 id="iris-account-heading">{t("account.title")}</h1>
      <p>{t("account.hint")}</p>
    </div></div>
    <div className="settings-grid">
      <section className="settings-card" aria-labelledby="iris-identity-heading">
        <h2 id="iris-identity-heading">{t("account.identityTitle")}</h2>
        <dl className="account-facts">
          <div><dt>{t("account.username")}</dt><dd>{account.username}</dd></div>
          <div><dt>{t("account.globalRole")}</dt><dd>{t(`accountUi.${account.role}`)}</dd></div>
        </dl>
        <form className="settings-form" onSubmit={(event) => { event.preventDefault(); void saveProfile(account.ui_locale, "display"); }}>
          <label htmlFor="iris-display-name">{t("account.displayName")}</label>
          <input id="iris-display-name" name="display-name" autoComplete="name" value={displayName}
            onChange={(event) => { setDisplayName(event.target.value); setProfileStatus(""); }}
            aria-describedby="iris-display-hint iris-profile-status" disabled={profileSaving} />
          <small id="iris-display-hint">{t("account.displayNameHint")}</small>
          <button className="primary-button" type="submit" disabled={profileSaving}>
            {t(profileSaving ? "account.savingDisplayName" : "account.saveDisplayName")}
          </button>
          <p id="iris-profile-status" className="form-status" role="status">{profileEdit === "correspondence" || profileStatus === "" ? "" : t(profileStatus)}</p>
        </form>
      </section>
      <section className="settings-card" aria-labelledby="iris-language-heading">
        <h2 id="iris-language-heading">{t("account.languagesTitle")}</h2>
        <p>{t("account.languagesHint")}</p>
        <div className="settings-form">
          <label htmlFor="iris-account-language">{t("account.uiLanguage")}</label>
          <select id="iris-account-language" name="ui-locale" value={account.ui_locale} onChange={(event) => void saveProfile(event.target.value, "interface")} disabled={profileSaving}>
            <option value="">{t("accountUi.browserLanguage")}</option>
            {supportedLocales.map((locale) => <option key={locale} value={locale}>{localeMetadata[locale].nativeName}</option>)}
          </select>
          <label htmlFor="iris-correspondence-language">{t("account.correspondenceLanguage")}</label>
          <select id="iris-correspondence-language" name="correspondence-locale" value={account.correspondence_locale}
            onChange={(event) => void saveProfile(account.ui_locale, "correspondence", event.target.value)}
            disabled={profileSaving} aria-describedby="iris-correspondence-hint iris-correspondence-status">
            <option value="">{t("account.correspondenceUnset")}</option>
            {supportedLocales.map((locale) => <option key={locale} value={locale}>{localeMetadata[locale].nativeName}</option>)}
          </select>
          <small id="iris-correspondence-hint">{t("account.correspondenceHint")}</small>
          <p id="iris-correspondence-status" className="form-status" role="status">{profileEdit === "correspondence" && profileStatus !== "" ? t(profileStatus) : ""}</p>
        </div>
      </section>
      <section className="settings-card" aria-labelledby="iris-password-heading">
        <h2 id="iris-password-heading">{t("account.passTitle")}</h2>
        <p>{t("account.passHint")}</p>
        <form className="settings-form" onSubmit={(event) => void savePassword(event)}>
          <label htmlFor="iris-current-password">{t("account.currentPass")}</label>
          <input id="iris-current-password" name="current-password" type="password" autoComplete="current-password" required value={currentPassword}
            onChange={(event) => { setCurrentPassword(event.target.value); setPasswordStatus(""); }} disabled={passwordSaving} />
          <label htmlFor="iris-new-password">{t("account.newPass")}</label>
          <input id="iris-new-password" name="new-password" type="password" autoComplete="new-password" required value={newPassword}
            onChange={(event) => { setNewPassword(event.target.value); setPasswordStatus(""); }} disabled={passwordSaving} />
          <label htmlFor="iris-confirm-password">{t("account.confirmPass")}</label>
          <input id="iris-confirm-password" name="confirm-password" type="password" autoComplete="new-password" required value={confirmation}
            onChange={(event) => { setConfirmation(event.target.value); setPasswordStatus(""); }} disabled={passwordSaving} />
          <button className="primary-button" type="submit" disabled={passwordSaving}>{t(passwordSaving ? "account.changingPass" : "account.changePass")}</button>
          <p className="form-status" role="status">{passwordStatus === "" ? "" : t(passwordStatus)}</p>
        </form>
      </section>
      <Assistants session={session} onSignedOut={onSignedOut} onHasOwn={setHasOwnAssistants} />
      <Computers session={session} onSignedOut={onSignedOut} onHasOwn={setHasOwnComputers} />
    </div>
    <OwnNotes served={session.notes} />
  </section>;
}
