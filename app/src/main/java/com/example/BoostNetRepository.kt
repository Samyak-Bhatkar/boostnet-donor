package com.example

import android.content.Context
import android.os.Build
import androidx.annotation.RequiresApi
import androidx.core.content.ContextCompat
import com.example.crypto.CryptoManager
import com.example.model.DonorConfig
import com.example.model.DonorState
import com.example.model.LogEntry
import com.example.model.LogLevel
import com.example.model.TelemetryStats
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.DataInputStream
import java.io.DataOutputStream
import java.net.InetSocketAddress
import java.net.Socket

class BoostNetRepository(private val context: Context) {

    @Volatile
    private var lastDisplayInfoTech: String? = null
    @Volatile
    private var networkCallbackRegistered = false
    @Volatile
    private var callbackRegisteredWithPhonePermission = false
    private var activeApi31Callback: Any? = null
    @Suppress("DEPRECATION")
    private var activeApi30Listener: android.telephony.PhoneStateListener? = null

    private val _donorState: MutableStateFlow<DonorState> = MutableStateFlow(DonorState.STOPPED)
    val donorState: StateFlow<DonorState> = _donorState.asStateFlow()

    private val _donorConfig: MutableStateFlow<DonorConfig> = MutableStateFlow(
        DonorConfig(
            nodeId = CryptoManager.getOrCreateNodeId(context),
            displayName = getDefaultDeviceName(),
            carrier = getDefaultCarrierName(),
            tech = getDefaultNetworkTech(),
            quotaLimitBytes = 2L * 1024 * 1024 * 1024 // 2 GB
        )
    )
    val donorConfig: StateFlow<DonorConfig> = _donorConfig.asStateFlow()

    private val _telemetryStats: MutableStateFlow<TelemetryStats> = MutableStateFlow(TelemetryStats())
    val telemetryStats: StateFlow<TelemetryStats> = _telemetryStats.asStateFlow()

    private val _logEntries: MutableStateFlow<List<LogEntry>> = MutableStateFlow(emptyList())
    val logEntries: StateFlow<List<LogEntry>> = _logEntries.asStateFlow()

    private val _sessionSecret: MutableStateFlow<String> = MutableStateFlow(CryptoManager.getOrCreateSessionSecret(context))
    val sessionSecret: StateFlow<String> = _sessionSecret.asStateFlow()

    private val _isPaired: MutableStateFlow<Boolean> = MutableStateFlow(CryptoManager.isPaired(context))
    val isPaired: StateFlow<Boolean> = _isPaired.asStateFlow()

    private val scope = CoroutineScope(Dispatchers.IO)

    init {
        addLog("BoostNet", "BoostNet repository initialized. Node ID: ${_donorConfig.value.nodeId}", LogLevel.INFO)
        registerNetworkCallback()
    }

    fun updateState(newState: DonorState, reason: String = "") {
        _donorState.value = newState
        _telemetryStats.value = _telemetryStats.value.copy(
            stateReason = if (reason.isNotEmpty()) reason else newState.label
        )
        addLog("StateMachine", "State changed to ${newState.name} ($reason)", LogLevel.INFO)
    }

    fun updateTelemetry(stats: TelemetryStats) {
        _telemetryStats.value = stats
    }

    fun updateConfig(config: DonorConfig) {
        _donorConfig.value = config
        addLog("Config", "Config updated: carrier=${config.carrier}, quota=${config.quotaLimitBytes / (1024 * 1024)}MB", LogLevel.INFO)
    }

    fun regenerateSessionSecret() {
        val newSecret = CryptoManager.generateNewSecret(context)
        _sessionSecret.value = newSecret
        _isPaired.value = false
        addLog("Crypto", "Generated new pairing session secret. Previous laptop sessions invalidated.", LogLevel.WARN)
    }

    fun setPairedSecret(secret: String) {
        CryptoManager.savePairedSecret(context, secret)
        _sessionSecret.value = secret
        _isPaired.value = true
        addLog("Crypto", "Laptop pairing successful. Session secret synchronized.", LogLevel.INFO)
    }

    
    fun unpair() {
        CryptoManager.unpair(context)
        _isPaired.value = false
        _sessionSecret.value = CryptoManager.getOrCreateSessionSecret(context)
        addLog("Crypto", "Unpaired from laptop.", LogLevel.WARN)
    }

    fun addLog(tag: String, message: String, level: LogLevel = LogLevel.INFO) {
        val entry = LogEntry(tag = tag, message = message, level = level)
        val currentList = _logEntries.value.toMutableList()
        currentList.add(0, entry)
        if (currentList.size > 200) {
            currentList.removeAt(currentList.lastIndex)
        }
        _logEntries.value = currentList
    }

    fun clearLogs() {
        _logEntries.value = emptyList()
    }

    suspend fun runLoopbackSelfTest(): String = withContext(Dispatchers.IO) {
        addLog("SelfTest", "Initiating SOCKS5 local loopback self-test...", LogLevel.INFO)
        if (_donorState.value == DonorState.STOPPED) {
            addLog("SelfTest", "Self-test failed: Donor node is STOPPED. Please start the service first.", LogLevel.ERROR)
            return@withContext "FAILED: Start donor node first"
        }

        try {
            val socksPort = _donorConfig.value.socksPort
            val wifiAddr = com.example.network.WifiNetworkMonitor.getWifiIpAddress(context)
            if (wifiAddr == null) {
                addLog("SelfTest", "Self-test skipped: Connect Wi-Fi or enable Hotspot so proxy binds a local IP.", LogLevel.WARN)
                return@withContext "FAILED: Connect Wi-Fi or turn on Hotspot first"
            }
            val socket = Socket()
            socket.soTimeout = 5000
            socket.connect(InetSocketAddress(wifiAddr.hostAddress, socksPort), 3000)

            val out = DataOutputStream(socket.getOutputStream())
            val `in` = DataInputStream(socket.getInputStream())

            // 1. Send SOCKS5 greeting with method 0x02 (Username/Password)
            out.writeByte(0x05)
            out.writeByte(0x01)
            out.writeByte(0x02)
            out.flush()

            val ver = `in`.readByte().toInt() and 0xFF
            val method = `in`.readByte().toInt() and 0xFF
            if (ver != 0x05 || method != 0x02) {
                socket.close()
                addLog("SelfTest", "Self-test failed: Server rejected auth method (ver=$ver, method=$method)", LogLevel.ERROR)
                return@withContext "FAILED: SOCKS5 auth negotiation rejected"
            }

            // 2. Send RFC 1929 Auth with pairing code / secret
            val token = _sessionSecret.value
            out.writeByte(0x01)
            out.writeByte("donor".length)
            out.write("donor".toByteArray())
            out.writeByte(token.length)
            out.write(token.toByteArray())
            out.flush()

            val authVer = `in`.readByte().toInt() and 0xFF
            val authStatus = `in`.readByte().toInt() and 0xFF
            if (authVer != 0x01 || authStatus != 0x00) {
                socket.close()
                addLog("SelfTest", "Self-test failed: RFC 1929 authentication error ($authStatus)", LogLevel.ERROR)
                return@withContext "FAILED: Authentication rejected"
            }

            // 3. Send CONNECT to Cloudflare public DNS (1.1.1.1:80)
            out.writeByte(0x05)
            out.writeByte(0x01) // CONNECT
            out.writeByte(0x00) // RSV
            out.writeByte(0x01) // IPv4
            out.write(byteArrayOf(1, 1, 1, 1))
            out.writeShort(80)
            out.flush()

            val repVer = `in`.readByte().toInt() and 0xFF
            val repCode = `in`.readByte().toInt() and 0xFF
            socket.close()

            if (repVer == 0x05 && repCode == 0x00) {
                addLog("SelfTest", "Self-test PASSED! SOCKS5 RFC 1929 auth and cellular routing verified.", LogLevel.INFO)
                return@withContext "PASSED: Cellular SOCKS5 routing active"
            } else {
                addLog("SelfTest", "Self-test returned SOCKS reply error: 0x%02x".format(repCode), LogLevel.WARN)
                return@withContext "FAILED: SOCKS reply code 0x%02x".format(repCode)
            }
        } catch (e: Exception) {
            addLog("SelfTest", "Self-test exception: ${e.message}", LogLevel.ERROR)
            return@withContext "FAILED: ${e.message}"
        }
    }

    private fun getDefaultDeviceName(): String {
        val model = Build.MODEL ?: "Device"
        val manufacturer = Build.MANUFACTURER ?: "Android"
        val cleanName = if (model.startsWith(manufacturer, ignoreCase = true)) {
            model
        } else {
            val capitalized = manufacturer.replaceFirstChar { if (it.isLowerCase()) it.titlecase() else it.toString() }
            "$capitalized $model"
        }
        return "$cleanName (Donor)"
    }


    fun getDefaultCarrierName(): String {
        try {
            val tm = context.getSystemService(Context.TELEPHONY_SERVICE) as? android.telephony.TelephonyManager
            val sm = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.LOLLIPOP_MR1) {
                context.getSystemService(Context.TELEPHONY_SUBSCRIPTION_SERVICE) as? android.telephony.SubscriptionManager
            } else null

            var rawCarrier: String? = null

            // Check default data subscription on dual SIM devices
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N && sm != null) {
                try {
                    val defaultDataSubId = android.telephony.SubscriptionManager.getDefaultDataSubscriptionId()
                    val activeSubInfo = sm.getActiveSubscriptionInfo(defaultDataSubId)
                    val displayName = activeSubInfo?.displayName?.toString()?.takeIf { it.isNotBlank() }
                    val carrierName = activeSubInfo?.carrierName?.toString()?.takeIf { it.isNotBlank() }
                    rawCarrier = carrierName ?: displayName
                } catch (e: Exception) {}
            }

            // Fallback to TelephonyManager SIM and Network operator names
            if (rawCarrier.isNullOrBlank()) {
                rawCarrier = tm?.simOperatorName?.takeIf { it.isNotBlank() }
                    ?: tm?.networkOperatorName?.takeIf { it.isNotBlank() }
            }

            val clean = rawCarrier?.trim() ?: ""
            return when {
                clean.contains("airtel", ignoreCase = true) || clean.contains("bharti", ignoreCase = true) -> "Airtel"
                clean.contains("jio", ignoreCase = true) -> "Jio"
                clean.startsWith("vi", ignoreCase = true) || clean.contains(" vi", ignoreCase = true) ||
                    clean.contains("vodafone", ignoreCase = true) || clean.contains("idea", ignoreCase = true) -> "Vi"
                clean.contains("bsnl", ignoreCase = true) -> "BSNL"
                clean.contains("mtnl", ignoreCase = true) -> "MTNL"
                clean.isNotBlank() -> clean
                else -> {
                    val simState = tm?.simState ?: android.telephony.TelephonyManager.SIM_STATE_UNKNOWN
                    if (simState == android.telephony.TelephonyManager.SIM_STATE_ABSENT) "No SIM" else "Cellular"
                }
            }
        } catch (e: Exception) {
            return "Cellular"
        }
    }

    fun getDefaultNetworkTech(): String {
        try {
            val tm = context.getSystemService(Context.TELEPHONY_SERVICE) as? android.telephony.TelephonyManager
            val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as? android.net.ConnectivityManager

            // --- 1. Check for 5G via TelephonyManager ServiceState ---
            // On Airtel 5G NSA, dataNetworkType reports LTE (13), but ServiceState reports:
            // nrState=CONNECTED, nrState=NOT_RESTRICTED, NR_NSA, isEnDcAvailable=true, isNrAvailable=true
            try {
                val ss = tm?.serviceState
                if (ss != null) {
                    val ssStr = ss.toString()
                    if (ssStr.contains("nrState=CONNECTED", ignoreCase = true) ||
                        ssStr.contains("nrState=NOT_RESTRICTED", ignoreCase = true) ||
                        ssStr.contains("NR_NSA", ignoreCase = true) ||
                        ssStr.contains("NR_ADVANCED", ignoreCase = true) ||
                        ssStr.contains("isEnDcAvailable=true", ignoreCase = true) ||
                        ssStr.contains("isNrAvailable=true", ignoreCase = true) ||
                        ssStr.contains("CellIdentityNr", ignoreCase = true)) {
                        return "5G"
                    }
                }
            } catch (e: Exception) {}

            // --- 2. Check exact data network type from TelephonyManager ---
            var rawNetType: Int? = null
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                try {
                    rawNetType = tm?.dataNetworkType
                } catch (e: Exception) {}
            }
            if (rawNetType == null || rawNetType == 0) {
                try {
                    @Suppress("DEPRECATION")
                    rawNetType = tm?.networkType
                } catch (e: Exception) {}
            }

            // 5G SA (Standalone): NETWORK_TYPE_NR (20)
            if (rawNetType == 20) {
                return "5G"
            }

            // Preserve authoritative TelephonyDisplayInfo state (5G NSA over LTE) across onResume refreshes
            if (lastDisplayInfoTech == "5G" && (rawNetType == null || rawNetType == 0 || rawNetType == 13 || rawNetType == 18)) {
                return "5G"
            }

            // --- 3. Check Cellular NetworkCapabilities (even if Wi-Fi is active) ---
            var cellularCaps: android.net.NetworkCapabilities? = null
            if (cm != null) {
                try {
                    val activeNet = cm.activeNetwork
                    val activeCaps = activeNet?.let { cm.getNetworkCapabilities(it) }
                    if (activeCaps != null && activeCaps.hasTransport(android.net.NetworkCapabilities.TRANSPORT_CELLULAR)) {
                        cellularCaps = activeCaps
                    } else {
                        // Scan for cellular transport across available networks
                        for (net in cm.allNetworks) {
                            val c = cm.getNetworkCapabilities(net)
                            if (c != null && c.hasTransport(android.net.NetworkCapabilities.TRANSPORT_CELLULAR)) {
                                cellularCaps = c
                                break
                            }
                        }
                    }
                } catch (e: Exception) {}
            }

            // Check if cellular link bandwidth indicates 5G
            if (cellularCaps != null) {
                val downstreamKbps = cellularCaps.linkDownstreamBandwidthKbps
                if (downstreamKbps >= 30_000) {
                    return "5G"
                }
            }

            when (rawNetType) {
                // 4G: LTE (13), IWLAN (18)
                13, 18 -> return "4G"
                // 3G: UMTS (3), EVDO (5, 6, 12), HSDPA (8), HSUPA (9), HSPA (10), HSPAP (15)
                3, 5, 6, 8, 9, 10, 12, 15 -> return "3G"
                // 2G: GPRS (1), EDGE (2), CDMA (4), 1xRTT (7), IDEN (11), GSM (16)
                1, 2, 4, 7, 11, 16 -> return "2G"
            }

            if (cellularCaps != null) {
                val downstreamKbps = cellularCaps.linkDownstreamBandwidthKbps
                return when {
                    downstreamKbps >= 10_000 -> "4G"
                    downstreamKbps >= 1_000 -> "3G"
                    downstreamKbps > 0 -> "2G"
                    else -> "5G"
                }
            }

            val tmSimState = tm?.simState ?: android.telephony.TelephonyManager.SIM_STATE_UNKNOWN
            return if (tmSimState == android.telephony.TelephonyManager.SIM_STATE_ABSENT) "" else "5G"
        } catch (e: Exception) {
            return "5G"
        }
    }

    @RequiresApi(Build.VERSION_CODES.R)
    private fun handleDisplayInfoChanged(telephonyDisplayInfo: android.telephony.TelephonyDisplayInfo) {
        val hasPhonePerm = ContextCompat.checkSelfPermission(
            context,
            android.Manifest.permission.READ_PHONE_STATE
        ) == android.content.pm.PackageManager.PERMISSION_GRANTED
        if (!hasPhonePerm) return

        val overrideType = telephonyDisplayInfo.overrideNetworkType
        val is5G = overrideType == android.telephony.TelephonyDisplayInfo.OVERRIDE_NETWORK_TYPE_NR_NSA ||
            overrideType == android.telephony.TelephonyDisplayInfo.OVERRIDE_NETWORK_TYPE_NR_ADVANCED ||
            telephonyDisplayInfo.networkType == android.telephony.TelephonyManager.NETWORK_TYPE_NR

        if (is5G) {
            lastDisplayInfoTech = "5G"
            if (_donorConfig.value.tech != "5G") {
                _donorConfig.value = _donorConfig.value.copy(tech = "5G")
                addLog("Network", "DisplayInfo listener: 5G NSA/NR detected", LogLevel.INFO)
            }
        } else if (telephonyDisplayInfo.networkType == android.telephony.TelephonyManager.NETWORK_TYPE_LTE) {
            lastDisplayInfoTech = "4G"
            if (_donorConfig.value.tech != "4G") {
                _donorConfig.value = _donorConfig.value.copy(tech = "4G")
                addLog("Network", "DisplayInfo listener: 4G LTE detected", LogLevel.INFO)
            }
        }
    }

    @RequiresApi(Build.VERSION_CODES.S)
    private fun registerApi31Callback(tm: android.telephony.TelephonyManager) {
        (activeApi31Callback as? android.telephony.TelephonyCallback)?.let {
            try {
                tm.unregisterTelephonyCallback(it)
            } catch (_: Exception) {}
        }
        val callback = object : android.telephony.TelephonyCallback(), android.telephony.TelephonyCallback.DisplayInfoListener {
            override fun onDisplayInfoChanged(telephonyDisplayInfo: android.telephony.TelephonyDisplayInfo) {
                handleDisplayInfoChanged(telephonyDisplayInfo)
            }
        }
        activeApi31Callback = callback
        tm.registerTelephonyCallback(ContextCompat.getMainExecutor(context), callback)
    }

    @Suppress("DEPRECATION")
    @RequiresApi(Build.VERSION_CODES.R)
    private fun registerApi30Listener(tm: android.telephony.TelephonyManager) {
        activeApi30Listener?.let {
            try {
                tm.listen(it, android.telephony.PhoneStateListener.LISTEN_NONE)
            } catch (_: Exception) {}
        }
        val listener = object : android.telephony.PhoneStateListener() {
            override fun onDisplayInfoChanged(telephonyDisplayInfo: android.telephony.TelephonyDisplayInfo) {
                handleDisplayInfoChanged(telephonyDisplayInfo)
            }
        }
        activeApi30Listener = listener
        tm.listen(listener, android.telephony.PhoneStateListener.LISTEN_DISPLAY_INFO_CHANGED)
    }

    private fun registerNetworkCallback() {
        val hasPhonePerm = ContextCompat.checkSelfPermission(
            context,
            android.Manifest.permission.READ_PHONE_STATE
        ) == android.content.pm.PackageManager.PERMISSION_GRANTED
        if (networkCallbackRegistered && (!hasPhonePerm || callbackRegisteredWithPhonePermission)) {
            return
        }
        try {
            val tm = context.getSystemService(Context.TELEPHONY_SERVICE) as? android.telephony.TelephonyManager ?: return
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                registerApi31Callback(tm)
                networkCallbackRegistered = true
                callbackRegisteredWithPhonePermission = hasPhonePerm
            } else if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                registerApi30Listener(tm)
                networkCallbackRegistered = true
                callbackRegisteredWithPhonePermission = hasPhonePerm
            }
        } catch (e: Exception) {
            addLog("Network", "DisplayInfo listener: ${e.message}", LogLevel.WARN)
        }
    }

    fun refreshNetworkInfo() {
        registerNetworkCallback()
        val detectedCarrier = getDefaultCarrierName()
        val detectedTech = getDefaultNetworkTech()
        val current = _donorConfig.value
        if (detectedCarrier != current.carrier || detectedTech != current.tech) {
            _donorConfig.value = current.copy(
                carrier = detectedCarrier,
                tech = detectedTech
            )
            addLog("Network", "Auto-detected carrier: $detectedCarrier, network: $detectedTech", LogLevel.INFO)
        }
    }

    companion object {
        @Volatile
        private var instance: BoostNetRepository? = null

        fun getInstance(context: Context): BoostNetRepository {
            return instance ?: synchronized(this) {
                instance ?: BoostNetRepository(context.applicationContext).also { instance = it }
            }
        }
    }
}
