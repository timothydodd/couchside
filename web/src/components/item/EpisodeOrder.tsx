import { useEffect, useState, type ReactNode } from "react";
import { ListOrdered } from "lucide-react";
import Modal from "../Modal";
import { ErrorNote, WarningNote } from "../ui";
import { api } from "../../lib/api";
import { errText } from "../../lib/errors";
import type { EpisodeOrder as Order, Item, ItemDetail } from "../../lib/types";

type Seasons = NonNullable<ItemDetail["seasons"]>;

const pad = (n: number) => String(n).padStart(2, "0");

/** The show's episodes as they're listed now, in the format the box takes. */
const listing = (seasons: Seasons) =>
  seasons
    .map((s) => s.episodes.map((e) => `s${pad(e.season)}e${pad(e.episode)} ${e.title}`.trimEnd()).join("\n"))
    .join("\n\n");

function Lines({ summary, lines }: { summary: ReactNode; lines: string[] }) {
  return (
    <details>
      <summary className="cursor-pointer">{summary}</summary>
      <div className="mt-1 max-h-32 overflow-y-auto whitespace-pre font-mono">{lines.join("\n")}</div>
    </details>
  );
}

/** How a saved list fits the show's episodes: what matched, and what was left over on either side. */
function Fit({ order }: { order: Order }) {
  const n = (count: number, one: string, many = `${one}s`) => `${count} ${count === 1 ? one : many}`;
  return (
    <div className="mt-3 flex flex-col gap-2">
      <div className="text-xs text-content-secondary">
        {order.matched} of {n(order.episodes, "episode")} found in your list by title.
      </div>
      {order.unmatched.length > 0 && (
        <WarningNote>
          <Lines
            summary={`${n(order.unmatched.length, "episode isn't", "episodes aren't")} in your list and ${order.unmatched.length === 1 ? "keeps its" : "keep their"} own number.`}
            lines={order.unmatched.map((e) => `s${pad(e.season)}e${pad(e.episode)} ${e.title}`)}
          />
        </WarningNote>
      )}
      {order.bad.length > 0 && (
        <WarningNote>
          <Lines summary={`${n(order.bad.length, "line")} couldn't be read (no number, no title, or a number used twice).`} lines={order.bad} />
        </WarningNote>
      )}
      {order.missing.length > 0 && (
        <div className="text-xs text-content-muted">
          <Lines summary={`${n(order.missing.length, "line names", "lines name")} an episode that isn't in the library.`} lines={order.missing} />
        </div>
      )}
    </div>
  );
}

/**
 * A show's episode order, set by hand: a list of "s01e02 Title" lines. Each
 * episode is found in the list by its title and is then listed and played
 * under the list's number. The files and the match keep their own numbering.
 */
export default function EpisodeOrder({ item, seasons, onClose, onSaved }: { item: Item; seasons: Seasons; onClose: () => void; onSaved: () => void }) {
  const [order, setOrder] = useState<Order | null>(null);
  const [text, setText] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  // Start from the saved list as it was typed, or the episodes as they are now.
  // Asked for afresh each time: a cached answer could be the list before the last save.
  useEffect(() => {
    let gone = false;
    api<Order>(`/api/items/${item.id}/episode-order`)
      .then((o) => {
        if (gone) return;
        setOrder(o);
        setText(o.text || listing(seasons));
      })
      .catch((e) => !gone && setErr(errText(e)));
    return () => {
      gone = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once, when the dialog opens
  }, [item.id]);

  const save = async (value: string) => {
    setBusy(true);
    setErr(null);
    try {
      const r = await api<Order>(`/api/items/${item.id}/episode-order`, { method: "PUT", json: { text: value } });
      onSaved();
      if (!value) return onClose();
      setOrder(r);
      setSaved(true);
    } catch (e) {
      setErr(errText(e));
    }
    setBusy(false);
  };

  return (
    <Modal label="Episode order" onClose={onClose} busy={busy} className="max-w-2xl p-4">
      <>
        <div className="text-base font-semibold text-content">Episode order for {item.title}</div>
        <p className="mt-1 text-xs text-content-muted">
          One episode per line, as <span className="font-mono">s01e02 Title</span>. Each episode is found in your list by its title and is then listed and played
          under your number. The files and the match aren't changed.
        </p>
        <textarea
          className="field mt-3 h-[45vh] min-h-48 w-full resize-y whitespace-pre font-mono text-xs leading-5"
          aria-label="Episodes, one per line"
          spellCheck={false}
          wrap="off"
          value={text ?? ""}
          disabled={text === null}
          onChange={(e) => setText(e.target.value)}
          placeholder={"s01e01 On Leather Wings\ns01e02 Christmas with the Joker"}
        />
        {order?.text && <Fit order={order} />}
        {err && (
          <div className="mt-3">
            <ErrorNote>{err}</ErrorNote>
          </div>
        )}
        <div className="mt-4 flex items-center gap-2">
          {order?.text && (
            <button className="btn-quiet" disabled={busy} onClick={() => void save("")}>
              Remove my order
            </button>
          )}
          <button className="btn-quiet ml-auto" disabled={busy} onClick={onClose}>
            {saved ? "Done" : "Cancel"}
          </button>
          <button className="btn-primary" disabled={busy || !text?.trim()} onClick={() => void save(text ?? "")}>
            <ListOrdered size={14} /> {busy ? "Saving…" : "Save order"}
          </button>
        </div>
      </>
    </Modal>
  );
}
