import { useEffect, useState } from "react";

import { ApiError, listPeople, type Person, type ThreadDetail } from "./api";

export function personName(person: Pick<Person, "display_name" | "username">): string {
  return person.display_name || person.username;
}

interface LoadedPeople {
  repository: string;
  /** Who can be named on mail from the repository. Null until it loads. */
  people: Person[] | null;
  failed: boolean;
}

const noPeople: LoadedPeople = { repository: "", people: null, failed: false };

/**
 * Who can be named on mail from a repository, read again at each revision. An account that may
 * not list them, and a hub that knows no people, answer 404: nobody can be named.
 */
export function usePeople(repository: string, revision: number): LoadedPeople {
  const [loaded, setLoaded] = useState(noPeople);
  useEffect(() => {
    if (repository === "") {
      return;
    }
    const controller = new AbortController();
    const set = (next: (current: LoadedPeople) => LoadedPeople) => {
      if (!controller.signal.aborted) {
        setLoaded(next);
      }
    };
    void listPeople(repository, controller.signal).then(
      (people) => set(() => ({ repository, people, failed: false })),
      (error: unknown) => set((current) => error instanceof ApiError && error.status === 404
        ? { repository, people: [], failed: false }
        : { repository, people: current.repository === repository ? current.people : null, failed: true }),
    );
    return () => controller.abort();
  }, [repository, revision]);
  return loaded.repository === repository ? loaded : noPeople;
}

/**
 * The unread messages of a shown thread that name the reader. Under a repository, only those sent
 * from it: the hub marks no others read in that view.
 */
export function unreadToYou(detail: ThreadDetail, repositoryId: string): string[] {
  return detail.messages
    .filter((message) => message.to_you?.read_at === null && (repositoryId === "" || message.repository_id === repositoryId))
    .map((message) => message.id);
}
