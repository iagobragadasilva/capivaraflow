<script lang="ts">
	import { confirmAction } from '#lib/ask/ask.svelte.js';
	import { onMount } from 'svelte';
	import { toast } from 'svelte-sonner';
	import { Archive, Download, Trash2, Plus } from '@lucide/svelte';
	import { api, ApiError } from '#lib/api.js';
	import { t, relTime } from '#lib/i18n/index.svelte.js';
	import { Button, buttonVariants } from '#lib/components/ui/button/index.js';
	import { Spinner } from '#lib/components/ui/spinner/index.js';
	import * as Item from '#lib/components/ui/item/index.js';
	import * as Collapsible from '#lib/components/ui/collapsible/index.js';
	import Tip from '#lib/components/Tip.svelte';
	import BackupSchedule from './BackupSchedule.svelte';
	import { describeSchedule } from '#lib/schedule.js';

	// Backups of the whole server (administrators): made on a schedule or now,
	// downloaded, deleted. Restoring needs the server stopped, so the panel
	// explains the command instead of offering a button.
	type Backup = { name: string; size: number; created: string; manifest?: { trigger: string; volumes?: string[] } };
	type State = {
		backups: Backup[]; dir: string; schedule: string; next?: string; keep: number; keepDays: number; volumes: boolean; database: 'included' | 'external';
		running: boolean; since?: string; lastError?: string;
	};

	let s = $state<State | null>(null);
	let failed = $state(false);
	let timer: ReturnType<typeof setTimeout> | undefined;

	// A backup runs in the background on the server; while one does, the
	// list is read again every few seconds until it ends.
	async function load(announce = false) {
		clearTimeout(timer);
		try {
			const was = s?.running;
			s = await api.get<State>('/backups');
			if (s.running) timer = setTimeout(() => load(true), 2500);
			else if (announce && was) {
				if (s.lastError) toast.error(t('backup.failed', { error: s.lastError }));
				else if (s.backups[0]) toast.success(t('backup.made', { size: size(s.backups[0].size) }));
			}
		} catch {
			failed = true;
		}
	}
	onMount(() => {
		load();
		return () => clearTimeout(timer);
	});

	async function make() {
		try {
			await api.post('/backups');
			await load(true);
		} catch (e) {
			toast.error(e instanceof ApiError ? e.message : t('error.generic'));
		}
	}

	async function remove(b: Backup) {
		if (!(await confirmAction({ title: t('backup.delete.title'), body: t('backup.delete.body', { name: b.name }), action: t('Delete'), destructive: true }))) return;
		try {
			await api.del(`/backups/${encodeURIComponent(b.name)}`);
			await load();
		} catch (e) {
			toast.error(e instanceof ApiError ? e.message : t('error.generic'));
		}
	}

	function size(n: number) {
		const u = ['B', 'KB', 'MB', 'GB', 'TB'];
		let i = 0;
		while (n >= 1024 && i < u.length - 1) {
			n /= 1024;
			i++;
		}
		return `${n.toFixed(i ? 1 : 0)} ${u[i]}`;
	}

	function retention(st: State) {
		if (st.keep > 0 && st.keepDays > 0) return t('backup.keep.both', { n: st.keep, days: st.keepDays });
		if (st.keep > 0) return t('backup.keep', { n: st.keep });
		if (st.keepDays > 0) return t('backup.keep.days', { days: st.keepDays });
		return t('backup.keep.all');
	}
</script>

<div class="rounded-xl border bg-card p-4">
	{#if failed}
		<p class="text-sm text-muted-foreground">{t('backup.unavailable')}</p>
	{:else if !s}
		<Spinner />
	{:else}
		<div class="flex flex-wrap items-start gap-3">
			<p class="min-w-60 flex-1 text-[13px] text-muted-foreground">
				{s.schedule ? describeSchedule(s.schedule) : t('backup.schedule.off')}
				{#if s.next}· {t('backup.next', { when: relTime(s.next) })}{/if}
				· {retention(s)}
				<br />
				{t('backup.where', { dir: s.dir })}
			</p>
			<Button size="sm" onclick={make} disabled={s.running}>
				{#if s.running}<Spinner />{t('backup.making')}{:else}<Plus data-icon="inline-start" />{t('backup.make')}{/if}
			</Button>
		</div>
		{#if s.running && s.since}
			<p class="mt-3 text-[13px] text-muted-foreground" role="status">{t('backup.running', { when: relTime(s.since) })}</p>
		{:else if s.lastError}
			<p class="mt-3 text-[13px] text-destructive" role="status">{t('backup.failed', { error: s.lastError })}</p>
		{/if}
		<BackupSchedule schedule={s.schedule} keep={s.keep} keepDays={s.keepDays} onsaved={(out) => (s = out)} />
		{#if s.database === 'external'}
			<p class="mt-3 text-[13px] text-warning">{t('backup.external')}</p>
		{/if}

		{#if s.backups.length}
			<Item.Group class="mt-4 gap-1.5">
				{#each s.backups as b (b.name)}
					<Item.Root variant="outline" size="sm">
						<Item.Media variant="icon"><Archive /></Item.Media>
						<Item.Content class="min-w-32">
							<Item.Title class="font-mono text-[13px]">{b.name}</Item.Title>
							<Item.Description>
								{relTime(b.created)} · {size(b.size)} · {b.manifest?.trigger === 'schedule' ? t('backup.by.schedule') : b.manifest?.trigger === 'update' ? t('backup.by.update') : t('backup.by.hand')}
							</Item.Description>
						</Item.Content>
						<Item.Actions>
							<Tip text={t('Download')}>
								{#snippet trigger(tip)}<a
										{...tip}
										class={buttonVariants({ variant: 'ghost', size: 'icon-sm' })}
										href="/api/v1/backups/{encodeURIComponent(b.name)}"
										download={b.name}
										aria-label={t('Download')}><Download /></a
									>{/snippet}
							</Tip>
							<Tip text={t('Delete')}>
								{#snippet trigger(tip)}<Button {...tip} variant="ghost" size="icon-sm" aria-label={t('Delete')} onclick={() => remove(b)}>
										<Trash2 />
									</Button>{/snippet}
							</Tip>
						</Item.Actions>
					</Item.Root>
				{/each}
			</Item.Group>
		{:else}
			<p class="mt-4 text-sm text-muted-foreground">{t('backup.none')}</p>
		{/if}

		<Collapsible.Root class="mt-4">
			<Collapsible.Trigger class="text-[13px] font-medium text-foreground underline-offset-4 hover:underline">
				{t('backup.restore.title')}
			</Collapsible.Trigger>
			<Collapsible.Content>
				<div class="mt-2 space-y-2 text-[13px] text-muted-foreground">
					<p>{t('backup.restore.body')}</p>
					<pre class="overflow-x-auto rounded-md bg-muted p-3 font-mono text-xs text-foreground">sudo capi local stop
sudo -u capivaraflow capi local restore {s.dir}/{s.backups[0]?.name ?? 'capivaraflow-….tar.gz'}
sudo capi local start</pre>
					<p>{t('backup.restore.key')}</p>
				</div>
			</Collapsible.Content>
		</Collapsible.Root>
	{/if}
</div>
