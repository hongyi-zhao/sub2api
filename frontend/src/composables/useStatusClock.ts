import { createSharedComposable, useNow } from '@vueuse/core'

// All rows share a single local clock, independent of list/network refresh.
export const useStatusClock = createSharedComposable(() => useNow({ interval: 1000 }))
