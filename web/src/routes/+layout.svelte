<script lang="ts">
	import type { Snippet } from 'svelte';
	import { KeyRound, Lock } from '@lucide/svelte';
	import '../app.css';
	import { AppShell } from '$lib/components/shell';
	import { Button, Input, SurfaceCard } from '$lib/components/ui';
	import { auth } from '$lib/stores/auth.svelte';
	import { realtime } from '$lib/stores/realtime.svelte';

	let { children }: { children: Snippet } = $props();

	let secretInput = $state('');

	$effect(() => {
		const ctrl = new AbortController();
		void auth.check(ctrl.signal);
		return () => ctrl.abort();
	});

	$effect(() => {
		if (!auth.ready) {
			realtime.disconnect();
			return;
		}
		realtime.connect();
		return () => {
			realtime.disconnect();
		};
	});

	async function handleUnlock(e: SubmitEvent): Promise<void> {
		e.preventDefault();
		const ok = await auth.login(secretInput);
		if (ok) {
			secretInput = '';
		}
	}
</script>

{#if !auth.checked}
	<div class="flex min-h-dvh items-center justify-center p-6">
		<div class="flex items-center gap-2.5 rounded-[var(--radius-pill)] bg-surface-raised px-4 py-2 text-xs font-medium text-ink-secondary shadow-[var(--shadow-card)]">
			<span class="size-2 animate-pulse rounded-full bg-mint-500"></span>
			<span>验证访问权限...</span>
		</div>
	</div>
{:else if auth.locked}
	<div class="flex min-h-dvh items-center justify-center p-4">
		<SurfaceCard variant="raised" padding="lg" class="w-full max-w-sm space-y-5">
			<div class="flex items-center gap-3">
				<div class="flex size-10 shrink-0 items-center justify-center rounded-[var(--radius-panel)] bg-tint-mint text-mint-700">
					<Lock class="size-5" />
				</div>
				<div class="min-w-0">
					<h1 class="truncate text-base font-bold tracking-tight text-ink-primary">omni-bot</h1>
					<p class="text-xs text-ink-muted">请输入静态访问密钥</p>
				</div>
			</div>

			<form class="space-y-3" onsubmit={handleUnlock}>
				<Input
					type="password"
					bind:value={secretInput}
					placeholder="输入访问密钥"
					autocomplete="current-password"
				>
					{#snippet leading()}
						<KeyRound class="size-4" />
					{/snippet}
				</Input>

				{#if auth.error}
					<div class="rounded-[var(--radius-control)] bg-tint-rose px-3 py-2 text-xs font-medium text-rose-600">
						{auth.error}
					</div>
				{/if}

				<Button type="submit" variant="primary" size="md" loading={auth.submitting} class="w-full">
					解锁控制台
				</Button>
			</form>
		</SurfaceCard>
	</div>
{:else}
	<AppShell>
		{@render children()}
	</AppShell>
{/if}
