# kotlinx.serialization keep rules
-keepattributes *Annotation*, InnerClasses
-dontnote kotlinx.serialization.AnnotationsKt

-keep,includedescriptorclasses class io.github.jsnjack.streambox.**$$serializer { *; }
-keepclassmembers class io.github.jsnjack.streambox.** {
    *** Companion;
}
-keepclasseswithmembers class io.github.jsnjack.streambox.** {
    kotlinx.serialization.KSerializer serializer(...);
}
