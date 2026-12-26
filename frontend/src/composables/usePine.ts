import { inject, type InjectionKey, type Ref, ref } from 'vue'

// Keep isolated views (including non-browser renderers) independent of browser storage.
export const pineKey: InjectionKey<Readonly<Ref<boolean>>> = Symbol('pine')
export function usePine() {
  return inject(pineKey, ref(false))
}
