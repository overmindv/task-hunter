package classifier

import (
	"strings"
	"testing"

	"github.com/overmindv/task-hunter/internal/parser/domain"
)

func TestClassifyDifficulty(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		task domain.Task
		want domain.Difficulty
	}{
		{
			name: "маркеры лёгкой задачи",
			task: domain.Task{
				Title:       "Простая задача",
				Description: "Самая простая задача на базовые операции. Подойдёт для начинающих.",
			},
			want: domain.DifficultyEasy,
		},
		{
			name: "маркеры сложной задачи",
			task: domain.Task{
				Title:       "Сложная задача",
				Description: "Это продвинутая задача на LCA и heavy-light декомпозицию. Требуется реализовать max flow алгоритм.",
			},
			want: domain.DifficultyHard,
		},
		{
			name: "средняя длина без маркеров",
			task: domain.Task{
				Title: "Обычная задача",
				Description: "Реализуйте функцию, которая принимает на вход список целых чисел и возвращает их сумму. " +
					"Используйте итеративный подход. Обработайте случай пустых данных. " +
					"Напишите проверки для корректности работы функции. " +
					"Это стандартная задача на операции с данными. " +
					"Добавим ещё несколько предложений, чтобы длина описания была достаточной, " +
					"но при этом она оставалась в диапазоне средних значений.",
			},
			want: domain.DifficultyMedium,
		},
		{
			name: "короткое описание",
			task: domain.Task{
				Title:       "A+B",
				Description: "Найдите сумму двух чисел.",
			},
			want: domain.DifficultyEasy,
		},
		{
			name: "длинное описание",
			task: domain.Task{
				Title:       "Complex problem",
				Description: strings.Repeat("x", 2500),
			},
			want: domain.DifficultyHard,
		},
		{
			name: "пустое описание",
			task: domain.Task{
				Title:       "",
				Description: "",
			},
			want: domain.DifficultyMedium,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			task := tt.task
			if err := NewRuleBasedClassifier().Classify(t.Context(), &task); err != nil {
				t.Fatalf("Classify: %v", err)
			}
			if task.Difficulty != tt.want {
				t.Errorf("difficulty = %s, want %s", task.Difficulty, tt.want)
			}
		})
	}
}

// TestDifficultyAnalyzer_Direct проверяет DifficultyAnalyzer напрямую.

func TestDifficultyAnalyzer_EasyMarker(t *testing.T) {
	t.Parallel()

	a := NewDifficultyAnalyzer()
	d := a.Analyze("Простая задача", "Базовый пример для начинающих", nil)
	if d != domain.DifficultyEasy {
		t.Errorf("expected Easy, got %s", d.String())
	}
}

func TestDifficultyAnalyzer_HardMarker(t *testing.T) {
	t.Parallel()

	a := NewDifficultyAnalyzer()
	d := a.Analyze("", "LCA и heavy-light декомпозиция", nil)
	if d != domain.DifficultyHard {
		t.Errorf("expected Hard, got %s", d.String())
	}
}

func TestDifficultyAnalyzer_MediumByDefault(t *testing.T) {
	t.Parallel()

	a := NewDifficultyAnalyzer()
	// Описание средней длины (300-2000 символов), без маркеров
	desc := "Напишите программу, которая читает данные из источника и выводит результат. " +
		"Программа должна корректно обрабатывать входные форматы. " +
		"Реализуйте функцию валидации: если данные некорректны, выведите сообщение. " +
		"Если в данных есть пропуски, обработайте их с использованием значения по умолчанию. " +
		"Это рядовая задача на работу с данными и стандартными операциями. " +
		"Добавим ещё несколько слов, чтобы перевалить за отметку в триста символов " +
		"и убедиться, что классификатор корректно определяет средний уровень."
	d := a.Analyze("Task", desc, nil)
	if d != domain.DifficultyMedium {
		t.Errorf("expected Medium, got %s", d.String())
	}
}

func TestDifficultyAnalyzer_EmptyTask(t *testing.T) {
	t.Parallel()

	a := NewDifficultyAnalyzer()
	d := a.Analyze("", "", nil)
	if d != domain.DifficultyMedium {
		t.Errorf("expected Medium for empty, got %s", d.String())
	}
}

func TestDifficultyAnalyzer_EasyMarkerOverridesLength(t *testing.T) {
	t.Parallel()

	a := NewDifficultyAnalyzer()
	// Длинный текст, но с easy маркерами
	longEasy := make([]byte, 2500)
	copy(longEasy, "Это базовая задача для начинающих. ")
	for i := 15; i < len(longEasy); i++ {
		longEasy[i] = 'x'
	}

	d := a.Analyze("Простая тема", string(longEasy), nil)
	if d != domain.DifficultyEasy {
		t.Errorf("expected Easy (markers override length), got %s", d.String())
	}
}
