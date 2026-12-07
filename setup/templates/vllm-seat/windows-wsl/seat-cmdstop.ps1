# seat-cmdstop.ps1 <seat> — llama-swap `cmdStop` for a vLLM seat whose engine runs in WSL.
# RENDERED; do not hand-edit.
#
# Like seat-cmd.ps1, ONE file serves every Windows seat of the tier: the table below maps the seat argument to the port the
# seat answers on (the same table, rendered from the same seats). A seat argument it does not hold logs the refusal and
# exits 5 before the marker is written or any task is started.
#
# A real stop, so an unload through llama-swap (ttl expiry, `gpu reserve --drain --unload-seat`,
# /api/models/unload, a llama-swap restart) truly frees the cards. It triggers the stop task in the
# operator's session — which runs seat_stop.sh with this seat's env file — and then WAITS until the
# port stops answering AND the start task has ended (a launch in progress keeps the port silent for 40 to
# 150 s), because reporting a stop that has not happened lets the next seat start against cards that are
# still held, and lets a launch nobody ended bring an engine up after the stop.
#
# It also leaves a marker for seat-cmd.ps1. That stub exits after 30 s of silence on every unload, as it does on a
# crash, and the marker is how it knows this stop already ran and needs no crash cleanup of its own.
param([Parameter(Mandatory)][string]$Seat)
$ErrorActionPreference = 'Continue'
$seats = @{
__SEAT_MAP__
}
$want = $seats[$Seat]
if ($null -eq $want) {
  "[$(Get-Date -Format s)] stop requested for unknown seat '$Seat': this stub serves $((@($seats.Keys) | Sort-Object) -join ', ') - nothing stopped" | Out-File -Append (Join-Path '__SEAT_DIR__' 'seat-cmd.log')
  exit 5
}
$base = "http://__PROXY_HOST__:$($want.Port)"
$log = Join-Path '__SEAT_DIR__' "seat-cmd-$Seat.log"
"[$(Get-Date -Format s)] stop requested" | Out-File -Append $log
# A marker that cannot be written costs the stub one redundant stop after this unload, never this stop.
try { Set-Content -LiteralPath (Join-Path '__SEAT_DIR__' "seat-stop-requested-$Seat") -Value (Get-Date -Format s) -ErrorAction Stop } catch {
  "[$(Get-Date -Format s)] could not leave the stop marker: $($_.Exception.Message)" | Out-File -Append $log
}
$startTask = "vllm-seat-$Seat"
$stopTask = "vllm-seat-stop-$Seat"
$asked = Get-Date
$stopAsked = $true
try { Start-ScheduledTask -TaskName $stopTask -ErrorAction Stop } catch {
  $stopAsked = $false
  "[$(Get-Date -Format s)] stop task failed to start: $($_.Exception.Message)" | Out-File -Append $log
}
# Stay inside the entry's unloadTimeout, which covers the engine plus the MP server.
#
# The stop is done when the port is silent AND the start task has ended. The port alone says nothing during a launch: the
# launcher prepares for 40 to 150 s before the engine binds it, so a stop that arrived then found the port silent, reported
# "seat stopped" five seconds later, and the engine came up afterwards with llama-swap listing no model (2026-11-29: it sat
# on the two cards a render had just been granted, for the render's 25 minutes). The start task runs for as long as the
# launcher or the engine lives, so while it still runs with the port silent the stop has not ended the launch: the stop task
# is run again (seat_stop.sh ends a launcher by the marker it leaves, and a first run can come before the launcher has
# written it), at most three times and never over a stop that is still running. A start task that outlives the whole wait
# is ended here, its client with it, and the stop is reported as not clean.
#
# It also waits until the stop task has BEGUN: ending a launcher is the first thing seat_stop.sh does, and a stop task that
# began only after this script had returned would meet the NEXT launch llama-swap starts.
$deadline = (Get-Date).AddSeconds(55)
$again = 0
$launching = $false
$stopSeen = $false
$stopRunning = $false
while ((Get-Date) -lt $deadline) {
  Start-Sleep 2
  $busy = $false
  try { $null = Invoke-RestMethod -Uri "$base/health" -TimeoutSec 2; $busy = $true } catch {}
  if ($busy) { $launching = $false; continue }
  $launching = ((Get-ScheduledTask -TaskName $startTask -ErrorAction SilentlyContinue).State -eq 'Running')
  $stopRunning = ((Get-ScheduledTask -TaskName $stopTask -ErrorAction SilentlyContinue).State -eq 'Running')
  if ($stopRunning) { $stopSeen = $true }
  if (-not $launching) {
    if ($stopRunning) { continue }
    $finished = (-not $stopAsked) -or $stopSeen
    if (-not $finished) {
      # Not running now and not seen running: either it finished between polls, or it has not begun.
      try { $finished = ((Get-ScheduledTaskInfo -TaskName $stopTask -ErrorAction Stop).LastRunTime -ge $asked.AddSeconds(-1)) } catch { $finished = $true }
    }
    if ($finished) { "[$(Get-Date -Format s)] seat stopped" | Out-File -Append $log; exit 0 }
    continue
  }
  if ((-not $stopRunning) -and $again -lt 3) {
    $again++
    "[$(Get-Date -Format s)] the port is silent but the start task is still running (a launch in progress the stop did not end) - running the stop task again ($again of 3)" | Out-File -Append $log
    $asked = Get-Date
    try { Start-ScheduledTask -TaskName $stopTask -ErrorAction Stop; $stopAsked = $true } catch {
      "[$(Get-Date -Format s)] stop task failed to start: $($_.Exception.Message)" | Out-File -Append $log
    }
  }
}
if ($launching) {
  "[$(Get-Date -Format s)] WARN: the start task was still running after 55 s with the port silent - ending the task, so its launch cannot bring an engine up after this stop" | Out-File -Append $log
  try { Stop-ScheduledTask -TaskName $startTask -ErrorAction Stop } catch {
    "[$(Get-Date -Format s)] could not end the start task: $($_.Exception.Message)" | Out-File -Append $log
  }
  exit 1
}
if (-not $busy) {
  if ($stopRunning) {
    "[$(Get-Date -Format s)] WARN: the port is silent and the start task has ended, but the stop task is still running after 55 s" | Out-File -Append $log
  } else {
    "[$(Get-Date -Format s)] WARN: the port is silent and the start task has ended, but the stop task was not seen to finish in 55 s" | Out-File -Append $log
  }
  exit 1
}
"[$(Get-Date -Format s)] WARN: seat still answering after 55 s" | Out-File -Append $log
exit 1
