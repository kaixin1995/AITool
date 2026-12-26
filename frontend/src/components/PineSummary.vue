<script setup lang="ts">
defineProps<{ items: Array<[string, number, ('good' | 'warn' | 'bad')?]> }>()
</script>

<template>
  <dl class="pine-summary">
    <div v-for="[label, count, tone] in items" :key="label" :class="tone">
      <dt>{{ label }}</dt><dd>{{ count.toLocaleString() }}</dd>
    </div>
  </dl>
</template>
