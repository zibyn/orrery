import { Pause, Play } from 'lucide-react'

import { Button } from '@/components/ui/button'
import { m } from '@/paraglide/messages'

export function NodePauseResumeButton({
  paused,
  size,
  resumeDisabled,
  pauseDisabled,
  onAction,
}: {
  paused: boolean | null
  size?: 'sm' | 'default'
  resumeDisabled: boolean
  pauseDisabled: boolean
  onAction: (verb: 'pause' | 'resume') => void
}) {
  if (paused) {
    return (
      <Button
        variant="outline"
        size={size}
        disabled={resumeDisabled}
        onClick={() => onAction('resume')}
      >
        <Play data-icon="inline-start" />
        {m.nodes_resume()}
      </Button>
    )
  }
  return (
    <Button
      variant="outline"
      size={size}
      disabled={pauseDisabled}
      onClick={() => onAction('pause')}
    >
      <Pause data-icon="inline-start" />
      {m.nodes_pause()}
    </Button>
  )
}
