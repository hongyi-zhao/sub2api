<template>
  <section class="space-y-3 border-t border-gray-100 pt-5 dark:border-dark-700">
    <div class="flex flex-col items-start gap-3 sm:flex-row sm:justify-between">
      <div>
        <label for="gateway-routing-mode" class="text-sm font-medium text-gray-700 dark:text-gray-300">
          {{ t('admin.settings.gatewayRouting.title') }}
        </label>
        <p class="mt-0.5 text-xs text-gray-500 dark:text-gray-400">
          {{ t('admin.settings.gatewayRouting.scope') }}
        </p>
      </div>
      <select
        id="gateway-routing-mode"
        v-model="draft.mode"
        class="input sm:max-w-xs"
        data-testid="gateway-routing-mode"
        aria-describedby="gateway-routing-help"
      >
        <option v-for="mode in routingModes" :key="mode" :value="mode">
          {{ t('admin.settings.gatewayRouting.labels.' + mode) }}
        </option>
      </select>
    </div>
    <p id="gateway-routing-help" class="text-xs text-gray-600 dark:text-gray-300">
      {{ t('admin.settings.gatewayRouting.help.' + draft.mode) }}
    </p>
    <label v-if="draft.mode === 'preferred'" class="block text-sm">
      {{ t('admin.settings.gatewayRouting.preferred') }}
      <input
        v-model="draft.preferred" inputmode="numeric" class="input mt-1" list="gateway-routing-accounts"
        data-testid="gateway-routing-preferred" @focus="loadAccountNames"
      />
    </label>
    <label v-if="draft.mode === 'sequential' || (draft.order && invalidOrder)" class="block text-sm">
      {{ t('admin.settings.gatewayRouting.sequence') }}
      <input
        v-model="draft.order" class="input mt-1" placeholder="3, 1, 2"
        data-testid="gateway-routing-sequence"
      />
    </label>
    <div
      v-if="draft.mode === 'free_first' || draft.mode === 'lowest_cost' || draft.hints.length"
      class="space-y-2 rounded-lg bg-gray-50 p-3 dark:bg-dark-800"
    >
      <p class="text-xs text-gray-600 dark:text-gray-300">{{ t('admin.settings.gatewayRouting.hints') }}</p>
      <div
        v-for="(hint, i) in draft.hints" :key="i"
        class="grid gap-2 sm:grid-cols-[1fr_1fr_1fr_auto] sm:items-end"
      >
        <label class="text-xs">
          {{ t('admin.settings.gatewayRouting.account') }}
          <input
            v-model="hint.account" inputmode="numeric" class="input mt-1" list="gateway-routing-accounts"
            data-testid="gateway-routing-account" @focus="loadAccountNames"
          />
        </label>
        <label class="text-xs">
          {{ t('admin.settings.gatewayRouting.plan') }}
          <select v-model="hint.plan" class="input mt-1" data-testid="gateway-routing-plan">
            <option value="auto">{{ t('admin.settings.gatewayRouting.auto') }}</option>
            <option value="free">{{ t('admin.settings.gatewayRouting.free') }}</option>
            <option value="paid">{{ t('admin.settings.gatewayRouting.paid') }}</option>
          </select>
        </label>
        <label class="text-xs">
          {{ t('admin.settings.gatewayRouting.cost') }}
          <input
            v-model="hint.cost" class="input mt-1" inputmode="decimal" data-testid="gateway-routing-cost"
            :placeholder="t('admin.settings.gatewayRouting.unknown')"
          />
        </label>
        <button type="button" class="btn btn-secondary" data-testid="gateway-routing-remove" @click="draft.hints.splice(i, 1)">
          {{ t('admin.settings.gatewayRouting.remove') }}
        </button>
      </div>
      <button
        type="button" class="btn btn-secondary" data-testid="gateway-routing-add"
        @click="draft.hints.push({ account: '', plan: 'auto', cost: '' })"
      >
        {{ t('admin.settings.gatewayRouting.add') }}
      </button>
    </div>
    <datalist id="gateway-routing-accounts">
      <option v-for="item in accounts" :key="item.id" :value="item.id">{{ item.name }} · {{ item.platform }}</option>
    </datalist>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api'
import { routingModes, routingPayload, type GatewayRoutingDraft } from './gatewayRouting'

const { t } = useI18n()
const draft = defineModel<GatewayRoutingDraft>({ required: true })
const invalidOrder = computed(() => routingPayload(draft.value) === 'invalidOrder')
const accounts = ref<{ id: number; name: string; platform: string }[]>([])
let loaded = false

// Account-list access is optional. Keep manual ID entry available with a
// narrower admin role, and only request suggestions after intentional focus.
async function loadAccountNames() {
  if (loaded) return
  loaded = true
  try {
    const result = await adminAPI.accounts.list(1, 100, { lite: 'true', sort_by: 'id', sort_order: 'asc' })
    accounts.value = result.items.map(({ id, name, platform }) => ({ id, name, platform }))
  } catch {
    // The settings save only needs an ID.
  }
}
</script>
