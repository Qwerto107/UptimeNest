<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import EmptyState from '@/components/EmptyState.vue'
const { t } = useI18n()
</script>
<template>
  <main class="public-main">
    <EmptyState :title="t('common.notFound')">
      <RouterLink class="ui-button ui-btn ui-btn-default ui-btn-md" to="/">{{ t('common.home') }}</RouterLink>
    </EmptyState>
  </main>
</template>
