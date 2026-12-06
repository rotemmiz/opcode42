package dev.opcode42.feature.notifications

import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage
import dagger.hilt.android.AndroidEntryPoint
import javax.inject.Inject
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.runBlocking

/** FCM transports an opaque relay envelope. The device authenticates it before displaying anything. */
@AndroidEntryPoint
class Opcode42MessagingService : FirebaseMessagingService() {
    @Inject lateinit var pushController: PushController
    @Inject lateinit var delivery: V2PushDelivery

    override fun onMessageReceived(message: RemoteMessage) {
        val deviceId = message.data["deviceID"] ?: return
        val box = message.data["box"] ?: return
        // Firebase already dispatches this callback on a worker thread.
        runBlocking(Dispatchers.IO) { delivery.receive(deviceId, box) }
    }

    override fun onNewToken(token: String) {
        pushController.onTokenRefreshed()
    }
}
