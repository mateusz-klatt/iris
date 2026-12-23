import { ApiError } from "./api";
import { getSession, type AccountSession } from "./accountApi";

/** Whether the browser session is over, which a refused write does not say by itself. */
export async function sessionEnded(session: AccountSession): Promise<boolean> {
  try {
    await getSession(undefined, session);
    return false;
  } catch (error) {
    return error instanceof ApiError && error.status === 401;
  }
}
