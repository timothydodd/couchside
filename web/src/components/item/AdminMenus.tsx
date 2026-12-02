import { useState } from "react";
import { Copy, Cpu, Eye, EyeOff, FastForward, FolderInput, FolderOpen, FolderOutput, ListOrdered, MoreHorizontal, Pencil, RefreshCw, RotateCcw, Scissors, Trash2 } from "lucide-react";
import { MenuButton, type MenuItem } from "../ui";
import EpisodeOrder from "./EpisodeOrder";
import FileUnder from "./FileUnder";
import { api } from "../../lib/api";
import { attempt, notify } from "../../lib/notices";
import type { DeleteResult, EpisodeRow, Item, ItemDetail, MediaFile } from "../../lib/types";
import { useRouter } from "../../stores/router";
import { useStatus } from "../../stores/status";
import { confirmDialog, promptDialog } from "../../lib/ask";

const episodeName = (e: EpisodeRow) =>
  `${e.airDate ? e.airDate : `S${e.season}·E${e.episode}`}${e.title ? ` "${e.title}"` : ""}`;

const queued = (what: string) => {
  notify(`${what}; progress is on the Activity page.`, "info");
  void useStatus.getState().refresh();
};

/** The "⋯" on an episode row, for admins: re-scan, encode, commercials, delete. */
export function EpisodeActions({ item, e, onChange, className = "tile-action" }: { item: Item; e: EpisodeRow; onChange: () => void; className?: string }) {
  const comskip = useStatus((s) => s.status?.comskip);
  const go = useRouter((s) => s.go);
  const file = `/api/files/${e.fileId}`;
  const readable = !e.problem;

  const items: MenuItem[] = [
    {
      id: "watched",
      label: e.watched ? "Mark unwatched" : "Mark watched",
      icon: e.watched ? <EyeOff size={15} /> : <Eye size={15} />,
      onSelect: attempt("Couldn't change watched", async () => {
        await api(`${file}/watched`, { method: "POST", json: { watched: !e.watched } });
        onChange();
      }),
    },
    {
      id: "rescan",
      label: "Re-scan file",
      detail: "Reads it again: length, codecs, episode number and a new still.",
      icon: <RefreshCw size={15} />,
      onSelect: attempt("Couldn't re-scan", async () => {
        await api(`${file}/rescan`, { method: "POST" });
        notify(`Re-scanned ${episodeName(e)}.`, "info");
        onChange();
      }),
    },
  ];
  if (readable) {
    items.push({
      id: "optimize",
      label: "Optimize",
      detail: "Encode a browser-friendly H.264 copy of this episode.",
      icon: <Cpu size={15} />,
      onSelect: attempt("Couldn't queue the encode", async () => {
        await api(`${file}/optimize`, { method: "POST" });
        queued(`Encoding ${episodeName(e)}`);
      }),
    });
    if (comskip)
      items.push({
        id: "commercials",
        label: "Find commercials",
        detail: "Runs detection on this episode, replacing any breaks found before.",
        icon: <Scissors size={15} />,
        onSelect: attempt("Couldn't start detection", async () => {
          await api(`${file}/commercials`, { method: "POST" });
          queued(`Looking for commercials in ${episodeName(e)}`);
        }),
      });
  }
  items.push({
    id: "delete",
    label: "Delete from disk",
    detail: "Removes the video file and its subtitles. This can't be undone.",
    icon: <Trash2 size={15} />,
    danger: true,
    onSelect: attempt("Couldn't delete", async () => {
      if (!(await confirmDialog({ title: `Delete ${episodeName(e)}?`, body: `Removes this episode of ${item.title} and its subtitles from disk. This can't be undone.`, action: "Delete", danger: true }))) return;
      const r = await api<DeleteResult>(file, { method: "DELETE" });
      notify(`Deleted ${episodeName(e)}.`, "info");
      if (r.itemsRemoved.includes(item.id)) go("/tv", { replace: true });
      else onChange();
    }),
  });

  return <MenuButton label="Episode actions" icon={<MoreHorizontal size={16} />} items={items} align="start" className={className} />;
}

/** The "⋯" on one of a movie's extras: rename it, make it a copy of the film instead, and the file actions. */
export function ExtraActions({ item, f, onChange }: { item: Item; f: MediaFile; onChange: () => void }) {
  const go = useRouter((s) => s.go);
  const file = `/api/files/${f.id}`;
  const name = f.extraTitle || "this extra";
  const items: MenuItem[] = [
    {
      id: "rename",
      label: "Rename",
      detail: "The name shown after the film's title.",
      icon: <Pencil size={15} />,
      onSelect: attempt("Couldn't rename", async () => {
        const t = await promptDialog({ title: "Rename this extra", body: `Shown after ${item.title}'s name.`, value: f.extraTitle, placeholder: "Behind the Scenes", maxLength: 200 });
        if (t == null || t === f.extraTitle) return;
        await api(`${file}/role`, { method: "PUT", json: { role: "extra", partNo: 0, extraTitle: t } });
        onChange();
      }),
    },
    {
      id: "copy",
      label: "This is a copy of the film",
      detail: "Not bonus material: list it with the film's other copies.",
      icon: <Copy size={15} />,
      onSelect: attempt("Couldn't change the file's role", async () => {
        await api(`${file}/role`, { method: "PUT", json: { role: "copy", partNo: 0, extraTitle: "" } });
        onChange();
      }),
    },
    {
      id: "watched",
      label: f.watched ? "Mark unwatched" : "Mark watched",
      icon: f.watched ? <EyeOff size={15} /> : <Eye size={15} />,
      onSelect: attempt("Couldn't change watched", async () => {
        await api(`${file}/watched`, { method: "POST", json: { watched: !f.watched } });
        onChange();
      }),
    },
    {
      id: "rescan",
      label: "Re-scan file",
      detail: "Reads it again: length, codecs and a new frame.",
      icon: <RefreshCw size={15} />,
      onSelect: attempt("Couldn't re-scan", async () => {
        await api(`${file}/rescan`, { method: "POST" });
        notify(`Re-scanned ${name}.`, "info");
        onChange();
      }),
    },
  ];
  if (!f.problem)
    items.push({
      id: "optimize",
      label: "Optimize",
      detail: "Encode a browser-friendly H.264 copy.",
      icon: <Cpu size={15} />,
      onSelect: attempt("Couldn't queue the encode", async () => {
        await api(`${file}/optimize`, { method: "POST" });
        queued(`Encoding ${name}`);
      }),
    });
  items.push({
    id: "delete",
    label: "Delete from disk",
    detail: "Removes the video file and its subtitles. This can't be undone.",
    icon: <Trash2 size={15} />,
    danger: true,
    onSelect: attempt("Couldn't delete", async () => {
      if (!(await confirmDialog({ title: `Delete ${name}?`, body: `Removes this extra of ${item.title} and its subtitles from disk. This can't be undone.`, action: "Delete", danger: true }))) return;
      const r = await api<DeleteResult>(file, { method: "DELETE" });
      notify(`Deleted ${name}.`, "info");
      if (r.itemsRemoved.includes(item.id)) go("/movies", { replace: true });
      else onChange();
    }),
  });
  return <MenuButton label={`Actions for ${name}`} icon={<MoreHorizontal size={16} />} items={items} align="start" className="tile-action" />;
}

/** The "⋯" beside Mark watched, for admins: jobs, the library's settings and delete for the whole movie or show (Edit is its own button). */
export function TitleActions({ item, seasons, onChange }: { item: Item; seasons?: ItemDetail["seasons"]; onChange: () => void }) {
  const comskip = useStatus((s) => s.status?.comskip);
  const go = useRouter((s) => s.go);
  const series = item.kind === "series";
  const what = series ? "episode" : "file";
  const count = (n: number) => `${n} ${what}${n === 1 ? "" : "s"}`;
  const [filing, setFiling] = useState(false);
  const [ordering, setOrdering] = useState(false);

  const items: MenuItem[] = [
    {
      id: "scan",
      label: "Scan library",
      detail: "Looks for new, changed and removed files in this title's library.",
      icon: <RefreshCw size={15} />,
      onSelect: attempt("Couldn't start the scan", async () => {
        await api(`/api/libraries/${item.libraryId}/scan`, { method: "POST" });
        queued("Scanning the library");
      }),
    },
    {
      id: "optimize",
      label: series ? "Optimize every episode" : "Optimize",
      detail: "Encode browser-friendly copies of files that can't play directly.",
      icon: <Cpu size={15} />,
      onSelect: attempt("Couldn't queue the encodes", async () => {
        const r = await api<{ queued: number }>(`/api/items/${item.id}/optimize`, { method: "POST" });
        if (r.queued) queued(`Encoding ${count(r.queued)}`);
        else notify(series ? "Every episode already plays in the browser or has an optimized copy." : "This already plays in the browser or has an optimized copy.", "info");
      }),
    },
  ];
  if (series)
    items.push({
      id: "intros",
      label: "Find intros",
      detail: "Compares each season's episodes to find the opening they share.",
      icon: <FastForward size={15} />,
      onSelect: attempt("Couldn't start looking for intros", async () => {
        await api(`/api/items/${item.id}/intros`, { method: "POST" });
        queued("Looking for intros");
      }),
    });
  if (series)
    items.push({
      id: "episode-order",
      label: "Episode order…",
      detail: "List and play the episodes in your own order, from a list of numbers and titles.",
      icon: <ListOrdered size={15} />,
      onSelect: () => setOrdering(true),
    });
  if (comskip) {
    const find = (redo: boolean) =>
      attempt("Couldn't start detection", async () => {
        const r = await api<{ queued: number }>(`/api/items/${item.id}/commercials`, { method: "POST", json: { redo } });
        if (r.queued) queued(`Looking for commercials in ${count(r.queued)}`);
        else notify(series ? "Every episode has already been checked for commercials." : "This has already been checked for commercials.", "info");
      });
    items.push(
      {
        id: "commercials",
        label: "Find commercials",
        detail: series ? "In episodes that haven't been checked yet." : "If it hasn't been checked yet.",
        icon: <Scissors size={15} />,
        onSelect: find(false),
      },
      {
        id: "commercials-redo",
        label: series ? "Check every episode again" : "Check for commercials again",
        detail: "Replaces the breaks found before.",
        icon: <RotateCcw size={15} />,
        onSelect: find(true),
      },
    );
  }
  if (!series && item.parentId)
    items.push({
      id: "unfile",
      label: "Unfile",
      detail: `Take it out of ${item.parentTitle}: back on the Movies page as a title of its own. Scans leave it there.`,
      icon: <FolderOutput size={15} />,
      onSelect: attempt("Couldn't unfile", async () => {
        await api(`/api/items/${item.id}/parent`, { method: "PUT", json: { parentId: null } });
        onChange();
      }),
    });
  else if (!series && !item.childCount)
    items.push({
      id: "file",
      label: "File under…",
      detail: "List it on another movie's page (a box set, a collection) instead of the Movies page.",
      icon: <FolderInput size={15} />,
      onSelect: () => setFiling(true),
    });
  items.push(
    {
      id: "library",
      label: "Library settings",
      detail: "The library this title is in: its folder, scans and every title's quality.",
      icon: <FolderOpen size={15} />,
      onSelect: () => go(`/libraries/${item.libraryId}`),
    },
    {
      id: "delete",
      label: series ? "Delete show from disk" : "Delete from disk",
      detail: `Removes ${series ? `all ${count(item.fileCount)}` : "the video files"} and their subtitles. This can't be undone.`,
      icon: <Trash2 size={15} />,
      danger: true,
      onSelect: attempt("Couldn't delete", async () => {
        if (!(await confirmDialog({ title: `Delete ${item.title}?`, body: `Removes ${series ? `all ${count(item.fileCount)}` : "the video files"} and their subtitles from disk. This can't be undone.`, action: series ? "Delete show" : "Delete", danger: true }))) return;
        await api<DeleteResult>(`/api/items/${item.id}`, { method: "DELETE" });
        notify(`Deleted ${item.title}.`, "info");
        go(series ? "/tv" : "/movies", { replace: true });
        onChange();
      }),
    },
  );

  return (
    <>
      <MenuButton label="More actions" icon={<MoreHorizontal size={16} />} items={items} align="end" className="btn-ghost !px-2.5 !py-2" />
      {filing && (
        <FileUnder
          item={item}
          onClose={() => setFiling(false)}
          onFiled={() => {
            setFiling(false);
            onChange();
          }}
        />
      )}
      {ordering && <EpisodeOrder item={item} seasons={seasons ?? []} onClose={() => setOrdering(false)} onSaved={onChange} />}
    </>
  );
}
