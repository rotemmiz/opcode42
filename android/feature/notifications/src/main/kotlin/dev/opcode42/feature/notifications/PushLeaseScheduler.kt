package dev.opcode42.feature.notifications

import android.app.job.JobInfo
import android.app.job.JobScheduler
import android.content.ComponentName
import android.content.Context
import android.util.Log
import dagger.hilt.android.qualifiers.ApplicationContext
import java.util.concurrent.TimeUnit
import javax.inject.Inject
import javax.inject.Singleton

@Singleton
class PushLeaseScheduler @Inject constructor(@ApplicationContext context: Context) {
    private val scheduler = context.getSystemService(JobScheduler::class.java)
    private val service = ComponentName(context, PushLeaseJobService::class.java)

    fun ensurePeriodic() = schedule(PERIODIC, replace = false) {
        setPeriodic(TimeUnit.MINUTES.toMillis(15))
    }

    fun runSoon(replace: Boolean = false) = schedule(ONE_SHOT, replace) {
        setBackoffCriteria(TimeUnit.SECONDS.toMillis(30), JobInfo.BACKOFF_POLICY_EXPONENTIAL)
    }

    fun verifiesActive(jobId: Int): Boolean = jobId == ONE_SHOT

    fun cancel() {
        scheduler?.cancel(PERIODIC)
        scheduler?.cancel(ONE_SHOT)
    }

    @Synchronized
    private fun schedule(id: Int, replace: Boolean, configure: JobInfo.Builder.() -> Unit) {
        val jobs = scheduler ?: return
        try {
            if (!replace && jobs.getPendingJob(id) != null) return
            val job = JobInfo.Builder(id, service)
                .setRequiredNetworkType(JobInfo.NETWORK_TYPE_ANY)
                .setPersisted(true)
                .apply(configure)
                .build()
            if (jobs.schedule(job) != JobScheduler.RESULT_SUCCESS) {
                Log.w("PushLeaseScheduler", "Could not schedule notification maintenance")
            }
        } catch (_: RuntimeException) {
            Log.w("PushLeaseScheduler", "Could not schedule notification maintenance")
        }
    }

    private companion object {
        const val PERIODIC = 0x4f343201
        const val ONE_SHOT = 0x4f343202
    }
}
