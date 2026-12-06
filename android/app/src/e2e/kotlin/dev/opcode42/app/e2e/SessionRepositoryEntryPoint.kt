package dev.opcode42.app.e2e

import dagger.hilt.EntryPoint
import dagger.hilt.InstallIn
import dagger.hilt.components.SingletonComponent
import dev.opcode42.core.data.SessionRepository

@EntryPoint
@InstallIn(SingletonComponent::class)
interface SessionRepositoryEntryPoint {
    fun sessionRepository(): SessionRepository
}
