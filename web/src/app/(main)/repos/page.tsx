"use client";

import * as React from "react";

import {
  BrainIcon,
  FolderGit2,
  GitBranchIcon,
  ListTreeIcon,
  Loader2Icon,
  PlusIcon,
  RefreshCwIcon,
  SearchIcon,
  Trash2Icon,
} from "lucide-react";
import { toast } from "sonner";

import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { t } from "@/i18n";
import type {
  CloneJob,
  CodeEntityMatch,
  Repo,
  RepoIndexState,
  RepoIndexStatus,
  RepoMap,
  RepoMemoryEntry,
} from "@/lib/api";
import { api } from "@/lib/api";
import { formatShortDateTime } from "@/lib/format";

const POLL_MS = 2000;
// A clone or index rarely takes longer than a few minutes; this cap only keeps
// a wedged job from polling forever.
const MAX_POLLS = 900;

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

const errorText = (e: unknown) => (e instanceof Error ? e.message : String(e));

/** IndexBadge renders the repo index lifecycle without hiding failures. */
function IndexBadge({ status }: { status: RepoIndexStatus }) {
  if (status === "done") {
    return (
      <Badge variant="secondary" className="font-normal">
        {t("indexed")}
      </Badge>
    );
  }
  if (status === "error") {
    return <Badge variant="destructive">{t("index failed")}</Badge>;
  }
  if (status === "running" || status === "queued") {
    return (
      <Badge variant="outline" className="gap-1 font-normal">
        <Loader2Icon className="size-3 animate-spin" />
        {status === "queued" ? t("queued") : t("indexing")}
      </Badge>
    );
  }
  return (
    <Badge variant="outline" className="text-muted-foreground font-normal">
      {t("not indexed")}
    </Badge>
  );
}

function StatsLine({ state }: { state?: RepoIndexState }) {
  if (state?.status !== "done" || !state.stats) return null;
  return (
    <p className="text-muted-foreground mt-1 flex flex-wrap gap-x-3 gap-y-0.5 text-xs">
      <span>{t("{count} files", { count: state.stats.files })}</span>
      <span>{t("{count} symbols", { count: state.stats.symbols })}</span>
      <span>{t("{count} edges", { count: state.stats.edges })}</span>
      {state.indexed_at && <span>{t("indexed {time}", { time: formatShortDateTime(state.indexed_at) })}</span>}
    </p>
  );
}

/** topLevelDir is the grouping key of the map's file list. */
function topLevelDir(path: string): string {
  const idx = path.indexOf("/");
  return idx > 0 ? path.slice(0, idx) : ".";
}

export default function ReposPage() {
  const [repos, setRepos] = React.useState<Repo[]>([]);
  const [states, setStates] = React.useState<Record<number, RepoIndexState>>({});
  const [busy, setBusy] = React.useState<Record<number, boolean>>({});
  const [loading, setLoading] = React.useState(true);
  const [loadError, setLoadError] = React.useState<string | null>(null);
  const aliveRef = React.useRef(true);
  // The mount cleanup resets the flag, so re-mounting (StrictMode in dev) must
  // set it back before load() trusts it.
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  const load = React.useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    try {
      const { repos: list } = await api.listRepos();
      if (!aliveRef.current) return;
      setRepos(list);
      const entries = await Promise.all(
        list.map(async (repo): Promise<[number, RepoIndexState]> => {
          try {
            return [repo.id, await api.repoIndexState(repo.id)];
          } catch {
            return [repo.id, { repo_id: repo.id, status: "never" }];
          }
        }),
      );
      if (!aliveRef.current) return;
      setStates(Object.fromEntries(entries));
    } catch (e) {
      if (aliveRef.current) setLoadError(errorText(e));
    } finally {
      if (aliveRef.current) setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  // A job started before this page opened (or by another tab) has no local
  // poller, so watch it here until it reaches done/error. Indexes started from
  // this page are polled by startIndex, which also reports their result.
  const reposRef = React.useRef(repos);
  const statesRef = React.useRef(states);
  const busyRef = React.useRef(busy);
  reposRef.current = repos;
  statesRef.current = states;
  busyRef.current = busy;
  const hasForeignRunningIndex = repos.some((repo) => {
    const status = states[repo.id]?.status;
    return (status === "queued" || status === "running") && !busy[repo.id];
  });
  React.useEffect(() => {
    if (!hasForeignRunningIndex) return;
    const timer = window.setInterval(() => {
      for (const repo of reposRef.current) {
        const status = statesRef.current[repo.id]?.status;
        if ((status !== "queued" && status !== "running") || busyRef.current[repo.id]) continue;
        void api
          .repoIndexState(repo.id)
          .then((next) => {
            if (aliveRef.current) setStates((prev) => ({ ...prev, [repo.id]: next }));
          })
          .catch(() => undefined);
      }
    }, POLL_MS);
    return () => window.clearInterval(timer);
  }, [hasForeignRunningIndex]);

  function setRepoBusy(repoID: number, value: boolean) {
    setBusy((prev) => ({ ...prev, [repoID]: value }));
  }

  // ---- add repo ----
  const [addOpen, setAddOpen] = React.useState(false);
  const [addError, setAddError] = React.useState<string | null>(null);
  const [adding, setAdding] = React.useState(false);
  const [addForm, setAddForm] = React.useState({ name: "", host_path: "", default_branch: "" });

  function openAdd() {
    setAddError(null);
    setAddForm({ name: "", host_path: "", default_branch: "" });
    setAddOpen(true);
  }

  async function submitAdd(e: React.FormEvent) {
    e.preventDefault();
    const name = addForm.name.trim();
    const hostPath = addForm.host_path.trim();
    if (!name) {
      setAddError(t("Please fill in the repository name"));
      return;
    }
    if (!hostPath) {
      setAddError(t("Please fill in the host path"));
      return;
    }
    setAdding(true);
    setAddError(null);
    try {
      await api.createRepo({
        name,
        host_path: hostPath,
        ...(addForm.default_branch.trim() ? { default_branch: addForm.default_branch.trim() } : {}),
      });
      toast.success(t('Repository "{name}" added', { name }));
      setAddOpen(false);
      await load();
    } catch (e) {
      setAddError(errorText(e));
    } finally {
      setAdding(false);
    }
  }

  // ---- clone repo ----
  const [cloneOpen, setCloneOpen] = React.useState(false);
  const [cloneError, setCloneError] = React.useState<string | null>(null);
  const [cloning, setCloning] = React.useState(false);
  const [cloneStatus, setCloneStatus] = React.useState<string | null>(null);
  const [cloneForm, setCloneForm] = React.useState({ url: "", name: "" });
  const cloneRunRef = React.useRef(0);

  function openClone() {
    setCloneError(null);
    setCloneStatus(null);
    setCloneForm({ url: "", name: "" });
    setCloneOpen(true);
  }

  function closeClone(open: boolean) {
    if (cloning) return;
    setCloneOpen(open);
    if (!open) setCloneError(null);
  }

  async function submitClone(e: React.FormEvent) {
    e.preventDefault();
    const url = cloneForm.url.trim();
    if (!url) {
      setCloneError(t("Please fill in the repository URL"));
      return;
    }
    const run = cloneRunRef.current + 1;
    cloneRunRef.current = run;
    setCloning(true);
    setCloneError(null);
    setCloneStatus(t("Starting clone…"));
    try {
      const name = cloneForm.name.trim();
      const { job_id } = await api.cloneRepo({ url, ...(name ? { name } : {}) });
      let job: CloneJob = { status: "queued" };
      for (let attempt = 0; attempt < MAX_POLLS; attempt++) {
        await sleep(POLL_MS);
        if (cloneRunRef.current !== run || !aliveRef.current) return;
        job = await api.cloneJob(job_id);
        if (cloneRunRef.current !== run) return;
        setCloneStatus(job.status === "queued" ? t("Queued…") : t("Cloning…"));
        if (job.status === "done" || job.status === "error") break;
      }
      if (job.status === "done") {
        toast.success(t('Repository "{name}" cloned', { name: job.repo?.name ?? name ?? url }));
        setCloneOpen(false);
        await load();
      } else if (job.status === "error") {
        setCloneError(job.error || t("Clone failed"));
      } else {
        setCloneError(t("The clone is still running; check back later."));
      }
    } catch (e) {
      if (aliveRef.current && cloneRunRef.current === run) setCloneError(errorText(e));
    } finally {
      if (aliveRef.current && cloneRunRef.current === run) {
        setCloning(false);
        setCloneStatus(null);
      }
    }
  }

  // ---- index ----
  async function startIndex(repo: Repo) {
    setRepoBusy(repo.id, true);
    setStates((prev) => ({ ...prev, [repo.id]: { repo_id: repo.id, status: "queued" } }));
    try {
      await api.repoIndex(repo.id);
      let state: RepoIndexState | null = null;
      for (let attempt = 0; attempt < MAX_POLLS; attempt++) {
        await sleep(POLL_MS);
        if (!aliveRef.current) return;
        state = await api.repoIndexState(repo.id);
        if (!aliveRef.current) return;
        setStates((prev) => ({ ...prev, [repo.id]: state as RepoIndexState }));
        if (state.status === "done" || state.status === "error") break;
      }
      if (state?.status === "done") {
        toast.success(t('Indexed "{name}"', { name: repo.name }));
      } else if (state?.status === "error") {
        toast.error(t("Index failed: {error}", { error: state.error || t("unknown error") }));
      } else {
        toast.error(t("The index is still running; check back later."));
      }
    } catch (e) {
      toast.error(t("Index failed: {error}", { error: errorText(e) }));
      // Let the next state read (or a reload) replace the optimistic badge.
      void api
        .repoIndexState(repo.id)
        .then((state) => {
          if (aliveRef.current) setStates((prev) => ({ ...prev, [repo.id]: state }));
        })
        .catch(() => undefined);
    } finally {
      if (aliveRef.current) setRepoBusy(repo.id, false);
    }
  }

  // ---- delete ----
  async function removeRepo(repo: Repo) {
    try {
      await api.deleteRepo(repo.id);
      toast.success(t('Repository "{name}" deleted', { name: repo.name }));
      setRepos((prev) => prev.filter((r) => r.id !== repo.id));
      setStates((prev) => {
        const next = { ...prev };
        delete next[repo.id];
        return next;
      });
    } catch (e) {
      toast.error(t("Delete failed: {error}", { error: errorText(e) }));
    }
  }

  // ---- map ----
  const [mapRepo, setMapRepo] = React.useState<Repo | null>(null);
  const [mapData, setMapData] = React.useState<RepoMap | null>(null);
  const [mapLoading, setMapLoading] = React.useState(false);
  const [mapError, setMapError] = React.useState<string | null>(null);
  const [mapQuery, setMapQuery] = React.useState("");
  const [mapSearching, setMapSearching] = React.useState(false);
  const [mapSearchError, setMapSearchError] = React.useState<string | null>(null);
  const [mapResults, setMapResults] = React.useState<CodeEntityMatch[] | null>(null);
  // The map is reopened on other repos from the same dialog; tie every read to
  // the repo it started for so a slow response cannot land on the wrong one.
  const mapRepoRef = React.useRef<Repo | null>(null);
  const mapReqRef = React.useRef(0);
  const mapSearchReqRef = React.useRef(0);

  async function openMap(repo: Repo) {
    const req = ++mapReqRef.current;
    mapRepoRef.current = repo;
    mapSearchReqRef.current += 1;
    setMapRepo(repo);
    setMapData(null);
    setMapError(null);
    setMapLoading(true);
    setMapQuery("");
    setMapResults(null);
    setMapSearchError(null);
    setMapSearching(false);
    try {
      const data = await api.repoMap(repo.id);
      if (!aliveRef.current || mapReqRef.current !== req || mapRepoRef.current?.id !== repo.id) return;
      setMapData(data);
    } catch (e) {
      if (!aliveRef.current || mapReqRef.current !== req || mapRepoRef.current?.id !== repo.id) return;
      setMapError(errorText(e));
    } finally {
      if (aliveRef.current && mapReqRef.current === req) setMapLoading(false);
    }
  }

  const mapGroups = React.useMemo(() => {
    const groups = new Map<string, { files: number; symbols: number; paths: string[] }>();
    for (const file of mapData?.files ?? []) {
      const top = topLevelDir(file.path);
      const group = groups.get(top) ?? { files: 0, symbols: 0, paths: [] };
      group.files += 1;
      group.symbols += file.symbols ?? 0;
      group.paths.push(file.path);
      groups.set(top, group);
    }
    return [...groups.entries()].sort((a, b) => b[1].symbols - a[1].symbols || a[0].localeCompare(b[0]));
  }, [mapData]);

  async function searchSymbols(e: React.FormEvent) {
    e.preventDefault();
    if (!mapRepo) return;
    const q = mapQuery.trim();
    if (!q) {
      setMapResults(null);
      setMapSearchError(null);
      return;
    }
    const req = ++mapSearchReqRef.current;
    const repoID = mapRepo.id;
    setMapSearching(true);
    setMapSearchError(null);
    try {
      const { results } = await api.searchCodeEntities({ repo_id: repoID, q, limit: 30 });
      if (!aliveRef.current || mapSearchReqRef.current !== req) return;
      setMapResults(results);
    } catch (e) {
      if (!aliveRef.current || mapSearchReqRef.current !== req) return;
      setMapResults([]);
      setMapSearchError(errorText(e));
    } finally {
      if (aliveRef.current && mapSearchReqRef.current === req) setMapSearching(false);
    }
  }

  // ---- memory ----
  const [memoryRepo, setMemoryRepo] = React.useState<Repo | null>(null);
  const [memory, setMemory] = React.useState<RepoMemoryEntry[]>([]);
  const [memoryLoading, setMemoryLoading] = React.useState(false);
  const [memoryRefreshing, setMemoryRefreshing] = React.useState(false);
  const [memoryError, setMemoryError] = React.useState<string | null>(null);

  // A dialog that is closed and reopened on another repo must never show the
  // previous repo's rows, so every memory read is tied to its repo and request.
  const memoryRepoRef = React.useRef<Repo | null>(null);
  const memoryReqRef = React.useRef(0);

  const loadMemory = React.useCallback(async (repo: Repo) => {
    const req = ++memoryReqRef.current;
    setMemoryLoading(true);
    setMemoryError(null);
    try {
      const { memory: rows } = await api.repoMemory(repo.id);
      if (!aliveRef.current || memoryReqRef.current !== req || memoryRepoRef.current?.id !== repo.id) return;
      setMemory(rows ?? []);
    } catch (e) {
      if (!aliveRef.current || memoryReqRef.current !== req || memoryRepoRef.current?.id !== repo.id) return;
      setMemory([]);
      setMemoryError(errorText(e));
    } finally {
      if (aliveRef.current && memoryReqRef.current === req) setMemoryLoading(false);
    }
  }, []);

  function openMemory(repo: Repo) {
    memoryRepoRef.current = repo;
    setMemoryRepo(repo);
    setMemory([]);
    void loadMemory(repo);
  }

  function closeMemory() {
    memoryRepoRef.current = null;
    setMemoryRepo(null);
  }

  async function refreshMemory() {
    const repo = memoryRepo;
    if (!repo) return;
    setMemoryRefreshing(true);
    setMemoryError(null);
    try {
      const { count } = await api.refreshRepoMemory(repo.id);
      toast.success(t("Extracted {count} memory entries", { count }));
      if (aliveRef.current && memoryRepoRef.current?.id === repo.id) await loadMemory(repo);
    } catch (e) {
      if (aliveRef.current) setMemoryError(errorText(e));
    } finally {
      if (aliveRef.current) setMemoryRefreshing(false);
    }
  }

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">{t("Repos")}</h1>
          <p className="text-muted-foreground text-sm">
            {t("Repository registry · code index, map and conventions memory")}
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" onClick={openClone}>
            <GitBranchIcon /> {t("Clone")}
          </Button>
          <Button onClick={openAdd}>
            <PlusIcon /> {t("Add repo")}
          </Button>
        </div>
      </div>

      {loading ? (
        <p className="text-muted-foreground flex items-center gap-2 text-sm">
          <Loader2Icon className="size-4 animate-spin" /> {t("Loading…")}
        </p>
      ) : loadError ? (
        <Card>
          <CardContent className="flex flex-col items-start gap-3 p-4">
            <p className="text-destructive text-sm">
              {t("Failed to load repositories: {error}", { error: loadError })}
            </p>
            <Button size="sm" variant="outline" onClick={() => void load()}>
              <RefreshCwIcon /> {t("Retry")}
            </Button>
          </CardContent>
        </Card>
      ) : repos.length === 0 ? (
        <Card className="flex flex-col items-center gap-4 border-dashed p-10 text-center">
          <FolderGit2 className="text-muted-foreground size-8" />
          <div className="grid gap-1">
            <p className="font-medium">{t("No repositories yet")}</p>
            <p className="text-muted-foreground text-sm">
              {t("Register a local checkout or clone a remote repository to index it.")}
            </p>
          </div>
          <div className="flex gap-2">
            <Button onClick={openAdd}>
              <PlusIcon /> {t("Add repo")}
            </Button>
            <Button variant="outline" onClick={openClone}>
              <GitBranchIcon /> {t("Clone")}
            </Button>
          </div>
        </Card>
      ) : (
        <div className="flex flex-col gap-3">
          {repos.map((repo) => {
            const state = states[repo.id];
            const status = state?.status ?? "never";
            const running = status === "running" || status === "queued";
            const indexing = busy[repo.id] === true;
            return (
              <Card key={repo.id}>
                <CardContent className="flex flex-col gap-3 p-4">
                  <div className="flex flex-wrap items-start gap-3">
                    <FolderGit2 className="text-muted-foreground mt-0.5 size-4 shrink-0" />
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="font-medium">{repo.name}</span>
                        <Badge variant="outline" className="gap-1 font-normal">
                          <GitBranchIcon className="size-3" /> {repo.default_branch || "main"}
                        </Badge>
                        <IndexBadge status={status} />
                      </div>
                      <p className="text-muted-foreground mt-1 truncate font-mono text-xs" title={repo.host_path}>
                        {repo.host_path}
                      </p>
                      <StatsLine state={state} />
                      {status === "error" && state?.error && (
                        <p className="text-destructive mt-1 text-xs">{state.error}</p>
                      )}
                    </div>
                    <div className="flex flex-wrap gap-2">
                      <Button
                        size="sm"
                        variant="outline"
                        disabled={running || indexing}
                        onClick={() => void startIndex(repo)}
                      >
                        {indexing ? (
                          <Loader2Icon className="animate-spin" />
                        ) : (
                          <RefreshCwIcon className={running ? "animate-spin" : ""} />
                        )}
                        {status === "done" ? t("Rebuild") : t("Index")}
                      </Button>
                      <Button size="sm" variant="outline" onClick={() => void openMap(repo)}>
                        <ListTreeIcon /> {t("Map")}
                      </Button>
                      <Button size="sm" variant="outline" onClick={() => openMemory(repo)}>
                        <BrainIcon /> {t("Memory")}
                      </Button>
                      <AlertDialog>
                        <AlertDialogTrigger asChild>
                          <Button size="icon-sm" variant="outline" aria-label={t("Delete repo")}>
                            <Trash2Icon className="text-destructive" />
                          </Button>
                        </AlertDialogTrigger>
                        <AlertDialogContent>
                          <AlertDialogHeader>
                            <AlertDialogTitle>{t('Delete repository "{name}"?', { name: repo.name })}</AlertDialogTitle>
                            <AlertDialogDescription>
                              {t(
                                "This removes the repository from ANVIL together with its code index and memory. The checkout on disk is left untouched.",
                              )}
                            </AlertDialogDescription>
                          </AlertDialogHeader>
                          <AlertDialogFooter>
                            <AlertDialogCancel>{t("Cancel")}</AlertDialogCancel>
                            <AlertDialogAction onClick={() => void removeRepo(repo)}>{t("Delete")}</AlertDialogAction>
                          </AlertDialogFooter>
                        </AlertDialogContent>
                      </AlertDialog>
                    </div>
                  </div>
                </CardContent>
              </Card>
            );
          })}
        </div>
      )}

      {/* Add repo */}
      <Dialog
        open={addOpen}
        onOpenChange={(open) => {
          if (adding) return;
          setAddOpen(open);
          if (open) setAddError(null);
        }}
      >
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t("Add repo")}</DialogTitle>
            <DialogDescription>
              {t("Register an existing local checkout. The path must be inside the server's allowed repo roots.")}
            </DialogDescription>
          </DialogHeader>
          <form className="grid gap-3" onSubmit={submitAdd}>
            <div className="grid gap-2">
              <Label htmlFor="repo-name">{t("Name")}</Label>
              <Input
                id="repo-name"
                placeholder="anvil"
                value={addForm.name}
                onChange={(e) => setAddForm((f) => ({ ...f, name: e.target.value }))}
              />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="repo-path">{t("Host path")}</Label>
              <Input
                id="repo-path"
                className="font-mono"
                placeholder="/srv/repos/anvil"
                value={addForm.host_path}
                onChange={(e) => setAddForm((f) => ({ ...f, host_path: e.target.value }))}
              />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="repo-branch">{t("Default branch")}</Label>
              <Input
                id="repo-branch"
                placeholder="main"
                value={addForm.default_branch}
                onChange={(e) => setAddForm((f) => ({ ...f, default_branch: e.target.value }))}
              />
            </div>
            {addError && <p className="text-destructive text-sm">{addError}</p>}
            <DialogFooter>
              <Button type="button" variant="outline" disabled={adding} onClick={() => setAddOpen(false)}>
                {t("Cancel")}
              </Button>
              <Button type="submit" disabled={adding}>
                {adding ? <Loader2Icon className="animate-spin" /> : <PlusIcon />} {t("Add repo")}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      {/* Clone repo */}
      <Dialog open={cloneOpen} onOpenChange={closeClone}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t("Clone repository")}</DialogTitle>
            <DialogDescription>
              {t("The server clones the URL into its repo root and registers it when the clone finishes.")}
            </DialogDescription>
          </DialogHeader>
          <form className="grid gap-3" onSubmit={submitClone}>
            <div className="grid gap-2">
              <Label htmlFor="clone-url">{t("Repository URL")}</Label>
              <Input
                id="clone-url"
                className="font-mono"
                placeholder="https://github.com/org/repo.git"
                value={cloneForm.url}
                onChange={(e) => setCloneForm((f) => ({ ...f, url: e.target.value }))}
              />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="clone-name">{t("Name (optional)")}</Label>
              <Input
                id="clone-name"
                placeholder={t("defaults to the repository name")}
                value={cloneForm.name}
                onChange={(e) => setCloneForm((f) => ({ ...f, name: e.target.value }))}
              />
            </div>
            {cloneStatus && cloning && (
              <p className="text-muted-foreground flex items-center gap-2 text-sm">
                <Loader2Icon className="size-4 animate-spin" /> {cloneStatus}
              </p>
            )}
            {cloneError && <p className="text-destructive text-sm">{cloneError}</p>}
            <DialogFooter>
              <Button type="button" variant="outline" disabled={cloning} onClick={() => closeClone(false)}>
                {t("Cancel")}
              </Button>
              <Button type="submit" disabled={cloning}>
                {cloning ? <Loader2Icon className="animate-spin" /> : <GitBranchIcon />} {t("Clone")}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      {/* Map */}
      <Dialog open={mapRepo !== null} onOpenChange={(open) => !open && setMapRepo(null)}>
        <DialogContent className="sm:max-w-3xl">
          <DialogHeader>
            <DialogTitle>{t("Code map · {name}", { name: mapRepo?.name ?? "" })}</DialogTitle>
            <DialogDescription>
              {t("Packages, files by top-level directory, and symbol search over the stored index.")}
            </DialogDescription>
          </DialogHeader>
          {mapLoading ? (
            <p className="text-muted-foreground flex items-center gap-2 text-sm">
              <Loader2Icon className="size-4 animate-spin" /> {t("Loading…")}
            </p>
          ) : mapError ? (
            <div className="grid gap-2">
              <p className="text-destructive text-sm">{t("Failed to load the map: {error}", { error: mapError })}</p>
              {mapRepo && (
                <Button size="sm" variant="outline" onClick={() => void openMap(mapRepo)}>
                  <RefreshCwIcon /> {t("Retry")}
                </Button>
              )}
            </div>
          ) : mapData ? (
            <div className="grid max-h-[65dvh] gap-4 overflow-y-auto pr-1">
              <div className="flex flex-wrap items-center gap-2 text-xs">
                <IndexBadge status={mapData.index.status} />
                {mapData.index.stats && (
                  <>
                    <span className="text-muted-foreground">
                      {t("{count} files", { count: mapData.index.stats.files })}
                    </span>
                    <span className="text-muted-foreground">
                      {t("{count} symbols", { count: mapData.index.stats.symbols })}
                    </span>
                    <span className="text-muted-foreground">
                      {t("{count} edges", { count: mapData.index.stats.edges })}
                    </span>
                  </>
                )}
                {Object.entries(mapData.counts ?? {}).map(([kind, count]) => (
                  <Badge key={kind} variant="outline" className="font-normal">
                    {kind} {count}
                  </Badge>
                ))}
              </div>

              <section className="grid gap-2">
                <h3 className="text-sm font-medium">{t("Packages ({count})", { count: mapData.packages.length })}</h3>
                {mapData.packages.length === 0 ? (
                  <p className="text-muted-foreground text-xs">{t("No packages in the index.")}</p>
                ) : (
                  <div className="flex flex-wrap gap-1.5">
                    {mapData.packages.map((pkg) => (
                      <span
                        key={`${pkg.path}:${pkg.language}`}
                        className="text-muted-foreground rounded border px-1.5 py-0.5 font-mono text-[11px]"
                      >
                        {pkg.path}
                        {pkg.language ? ` · ${pkg.language}` : ""}
                      </span>
                    ))}
                  </div>
                )}
              </section>

              <section className="grid gap-2">
                <h3 className="text-sm font-medium">
                  {t("Files by top-level directory ({count})", { count: mapGroups.length })}
                </h3>
                {mapGroups.length === 0 ? (
                  <p className="text-muted-foreground text-xs">{t("No files in the index.")}</p>
                ) : (
                  <div className="grid gap-1">
                    {mapGroups.map(([dir, group]) => (
                      <details key={dir} className="rounded border px-2 py-1.5">
                        <summary className="flex cursor-pointer items-center gap-2 text-sm">
                          <span className="font-mono">{dir}</span>
                          <span className="text-muted-foreground text-xs">
                            {t("{files} files · {symbols} symbols", { files: group.files, symbols: group.symbols })}
                          </span>
                        </summary>
                        <div className="text-muted-foreground mt-1 grid gap-0.5 pl-3 font-mono text-[11px]">
                          {group.paths.slice(0, 200).map((path) => (
                            <span key={path} className="truncate" title={path}>
                              {path}
                            </span>
                          ))}
                          {group.paths.length > 200 && <span>+{group.paths.length - 200}…</span>}
                        </div>
                      </details>
                    ))}
                  </div>
                )}
              </section>

              <section className="grid gap-2">
                <h3 className="text-sm font-medium">{t("Find a symbol")}</h3>
                <form className="flex gap-2" onSubmit={searchSymbols}>
                  <Input
                    placeholder={t("Symbol or file substring")}
                    value={mapQuery}
                    onChange={(e) => setMapQuery(e.target.value)}
                  />
                  <Button type="submit" size="sm" variant="outline" disabled={mapSearching}>
                    {mapSearching ? <Loader2Icon className="animate-spin" /> : <SearchIcon />} {t("Search")}
                  </Button>
                </form>
                {mapSearchError && <p className="text-destructive text-xs">{mapSearchError}</p>}
                {mapResults !== null &&
                  (mapResults.length === 0 ? (
                    <p className="text-muted-foreground text-xs">{t("No matching symbols.")}</p>
                  ) : (
                    <div className="grid gap-1">
                      {mapResults.map((hit, index) => (
                        <div
                          key={`${hit.kind}:${hit.path}:${hit.line}:${hit.symbol}:${index}`}
                          className="flex flex-wrap items-center gap-2 text-xs"
                        >
                          <Badge variant="outline" className="font-normal">
                            {hit.kind}
                          </Badge>
                          <span className="font-mono">{hit.symbol}</span>
                          <span className="text-muted-foreground font-mono">
                            {hit.path}:{hit.line}
                          </span>
                        </div>
                      ))}
                    </div>
                  ))}
              </section>
            </div>
          ) : null}
        </DialogContent>
      </Dialog>

      {/* Memory */}
      <Dialog open={memoryRepo !== null} onOpenChange={(open) => !open && closeMemory()}>
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{t("Memory · {name}", { name: memoryRepo?.name ?? "" })}</DialogTitle>
            <DialogDescription>
              {t("Conventions extracted from the repository's Markdown; refreshed after each index.")}
            </DialogDescription>
          </DialogHeader>
          <div className="flex items-center justify-between">
            <span className="text-muted-foreground text-sm">{t("{count} entries", { count: memory.length })}</span>
            <Button size="sm" variant="outline" disabled={memoryLoading || memoryRefreshing} onClick={refreshMemory}>
              <RefreshCwIcon className={memoryRefreshing ? "animate-spin" : ""} /> {t("Refresh")}
            </Button>
          </div>
          {memoryError && <p className="text-destructive text-sm">{memoryError}</p>}
          <div className="max-h-[55dvh] overflow-y-auto">
            {memoryLoading ? (
              <p className="text-muted-foreground flex items-center gap-2 text-sm">
                <Loader2Icon className="size-4 animate-spin" /> {t("Loading…")}
              </p>
            ) : memory.length === 0 ? (
              <p className="text-muted-foreground text-sm">
                {t("No memory yet; refresh to extract it from the repository's Markdown.")}
              </p>
            ) : (
              <div className="flex flex-col divide-y">
                {memory.map((entry) => (
                  <div key={entry.id} className="grid gap-1 py-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge variant="outline" className="font-normal">
                        {entry.kind}
                      </Badge>
                      <span className="text-muted-foreground font-mono text-[11px]">{entry.source}</span>
                      {entry.confidence && (
                        <span className="text-muted-foreground text-[11px]">{entry.confidence}</span>
                      )}
                    </div>
                    <p className="text-sm leading-relaxed whitespace-pre-wrap">{entry.text}</p>
                  </div>
                ))}
              </div>
            )}
          </div>
        </DialogContent>
      </Dialog>
    </div>
  );
}
